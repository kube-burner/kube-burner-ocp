// Copyright 2025 The Kube-burner Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package measurements

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/kube-burner/kube-burner/v2/pkg/config"
	"github.com/kube-burner/kube-burner/v2/pkg/measurements"
	"github.com/kube-burner/kube-burner/v2/pkg/measurements/types"
	"github.com/kube-burner/kube-burner/v2/pkg/util/fileutils"
	log "github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

const (
	cncRoutersMeasurementName      = "cncRoutersMeasurement"
	cncRoutersQuantilesMeasurement = "cncRoutersQuantilesMeasurement"

	ovnkubeNs           = "openshift-ovn-kubernetes"
	ovnkubeNodeLabel    = "app=ovnkube-node"
	ovnkubeContainer    = "ovnkube"
	connectRouterPrefix = "connect_router_"

	routerPollInterval = 5 * time.Second
	routerExecTimeout  = 60 * time.Second
)

// UDNCNCRouterTimeout is set by the udn-cnc workload (--cnc-ready-timeout) and
// bounds how long cncRouters waits for every ovnkube-node pod to see all connect
// routers in its OVN northbound database.
var UDNCNCRouterTimeout = 20 * time.Minute

var supportedCncRoutersJobTypes = []config.JobType{config.CreationJob}

// connectRouterRe matches connect router names in `ovn-nbctl show` output.
// The name is repeated on the router line and its port lines, so results are
// deduplicated into a set by parseConnectRouters.
var connectRouterRe = regexp.MustCompile(`connect_router_[A-Za-z0-9][A-Za-z0-9.-]*`)

type cncRoutersMetric struct {
	Timestamp           time.Time `json:"timestamp"`
	MetricName          string    `json:"metricName"`
	UUID                string    `json:"uuid"`
	JobName             string    `json:"jobName,omitempty"`
	Pod                 string    `json:"pod"`
	Node                string    `json:"node"`
	RoutersReadyLatency int       `json:"routersReadyLatency"`
}

// cncRouters gates the job until the OVN northbound database on every
// ovnkube-node pod contains one connect router per ClusterNetworkConnect
// created by the job. It acts both as a hard gate (Stop returns an error on
// timeout, failing the run) and as a latency measurement (per-pod time until
// its NBDB view contains all expected routers).
type cncRouters struct {
	measurements.BaseMeasurement
	dynamicClient dynamic.Interface
	timeout       time.Duration
	start         time.Time
}

type cncRoutersMeasurementFactory struct {
	measurements.BaseMeasurementFactory
}

func NewCncRoutersMeasurementFactory(configSpec config.Spec, measurement types.Measurement, metadata map[string]any, labelSelector string) (measurements.MeasurementFactory, error) {
	return cncRoutersMeasurementFactory{
		measurements.NewBaseMeasurementFactory(configSpec, measurement, metadata, labelSelector),
	}, nil
}

func (f cncRoutersMeasurementFactory) NewMeasurement(jobConfig *config.Job, clientSet kubernetes.Interface, restConfig *rest.Config, embedCfg *fileutils.EmbedConfiguration) measurements.Measurement {
	return &cncRouters{
		BaseMeasurement: f.NewBaseLatency(jobConfig, clientSet, restConfig, cncRoutersMeasurementName, cncRoutersQuantilesMeasurement, embedCfg),
		dynamicClient:   dynamic.NewForConfigOrDie(restConfig),
		timeout:         UDNCNCRouterTimeout,
	}
}

func (c *cncRouters) Start(measurementWg *sync.WaitGroup) error {
	defer measurementWg.Done()
	c.LatencyQuantiles, c.NormLatencies = nil, nil
	c.Metrics = sync.Map{}
	c.start = time.Now().UTC()
	return nil
}

func (c *cncRouters) Collect(measurementWg *sync.WaitGroup) {
	defer measurementWg.Done()
}

func (c *cncRouters) Stop() error {
	if c.JobConfig.SkipIndexing {
		return nil
	}
	if err := c.waitAllRouters(); err != nil {
		return err
	}
	return c.StopMeasurement(c.normalizeMetrics, c.getLatency)
}

// expectedRouters returns the set of connect router names expected from the
// ClusterNetworkConnects created by this job: one connect_router_<cnc-name>
// per CNC.
func (c *cncRouters) expectedRouters() (map[string]bool, error) {
	list, err := c.dynamicClient.Resource(cncGVR).List(context.TODO(), metav1.ListOptions{
		LabelSelector: fmt.Sprintf("kube-burner.io/job=%s", c.JobConfig.Name),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list ClusterNetworkConnects for job %s: %v", c.JobConfig.Name, err)
	}
	set := make(map[string]bool, len(list.Items))
	for i := range list.Items {
		name, found, _ := unstructured.NestedString(list.Items[i].UnstructuredContent(), "metadata", "name")
		if !found || name == "" {
			continue
		}
		set[connectRouterPrefix+name] = true
	}
	return set, nil
}

// waitAllRouters polls every running ovnkube-node pod until its `ovn-nbctl
// show` output contains every expected connect router. It returns an error
// listing the missing routers per pod when the timeout is reached.
func (c *cncRouters) waitAllRouters() error {
	expected, err := c.expectedRouters()
	if err != nil {
		return err
	}
	if len(expected) == 0 {
		return fmt.Errorf("no ClusterNetworkConnect resources found for job %s; cannot verify connect routers", c.JobConfig.Name)
	}

	pods, err := c.ClientSet.CoreV1().Pods(ovnkubeNs).List(context.TODO(), metav1.ListOptions{
		LabelSelector: ovnkubeNodeLabel,
	})
	if err != nil {
		return fmt.Errorf("failed to list ovnkube-node pods in %s: %v", ovnkubeNs, err)
	}
	var running []corev1.Pod
	for _, p := range pods.Items {
		if p.Status.Phase == corev1.PodRunning {
			running = append(running, p)
		}
	}
	if len(running) == 0 {
		return fmt.Errorf("no running ovnkube-node pods found in %s", ovnkubeNs)
	}

	timeout := c.timeout
	if timeout <= 0 {
		timeout = 20 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	log.Infof("Waiting up to %v for %d connect routers to appear on all %d ovnkube-node pods", timeout, len(expected), len(running))

	verified := make(map[string]time.Time) // pod name -> time all routers were seen
	missing := make(map[string][]string)   // pod name -> routers still missing
	var mu sync.Mutex
	var lastExecErr error

	for {
		// One exec per not-yet-verified pod, in parallel; each result updates
		// verified or missing.
		var wg sync.WaitGroup
		for _, pod := range running {
			if _, ok := verified[pod.Name]; ok {
				continue
			}
			wg.Add(1)
			go func(pod corev1.Pod) {
				defer wg.Done()
				routers, err := c.listConnectRouters(pod)
				if err != nil {
					mu.Lock()
					lastExecErr = err
					delete(missing, pod.Name)
					mu.Unlock()
					return
				}
				var podMissing []string
				for r := range expected {
					if !routers[r] {
						podMissing = append(podMissing, r)
					}
				}
				mu.Lock()
				defer mu.Unlock()
				if len(podMissing) > 0 {
					missing[pod.Name] = podMissing
					return
				}
				delete(missing, pod.Name)
				t := time.Now().UTC()
				c.Metrics.Store(pod.Name, cncRoutersMetric{
					Timestamp:           t,
					MetricName:          cncRoutersMeasurementName,
					UUID:                c.Uuid,
					JobName:             c.JobConfig.Name,
					Pod:                 pod.Name,
					Node:                pod.Spec.NodeName,
					RoutersReadyLatency: int(t.Sub(c.start).Milliseconds()),
				})
				verified[pod.Name] = t
			}(pod)
		}
		wg.Wait()

		mu.Lock()
		if len(verified) == len(running) {
			mu.Unlock()
			log.Infof("All connect routers converged on every ovnkube-node pod")
			return nil
		}
		if time.Now().After(deadline) {
			err := fmt.Errorf("timed out after %v waiting for connect routers: only %d/%d ovnkube-node pods have all %d expected routers; missing: %v; last exec error: %v",
				timeout, len(verified), len(running), len(expected), missing, lastExecErr)
			mu.Unlock()
			return err
		}
		mu.Unlock()
		time.Sleep(routerPollInterval)
	}
}

// listConnectRouters execs `ovn-nbctl show` in the given ovnkube-node pod and
// returns the set of connect router names present in its NBDB view.
func (c *cncRouters) listConnectRouters(pod corev1.Pod) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), routerExecTimeout)
	defer cancel()

	var stdout, stderr bytes.Buffer
	req := c.ClientSet.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(pod.Name).
		Namespace(pod.Namespace).
		SubResource("exec")
	req.VersionedParams(&corev1.PodExecOptions{
		Container: ovnkubeContainer,
		Command:   []string{"ovn-nbctl", "show"},
		Stdout:    true,
		Stderr:    true,
	}, scheme.ParameterCodec)

	executor, err := remotecommand.NewSPDYExecutor(c.RestConfig, "POST", req.URL())
	if err != nil {
		return nil, fmt.Errorf("failed to create executor for %s/%s: %v", pod.Namespace, pod.Name, err)
	}
	if err := executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: &stdout,
		Stderr: &stderr,
	}); err != nil {
		return nil, fmt.Errorf("ovn-nbctl exec in %s/%s failed: %v\nstderr: %s", pod.Namespace, pod.Name, err, stderr.String())
	}
	return parseConnectRouters(stdout.String()), nil
}

// parseConnectRouters extracts the connect router names found in `ovn-nbctl
// show` output as a deduplicated set.
func parseConnectRouters(output string) map[string]bool {
	names := connectRouterRe.FindAllString(output, -1)
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	return set
}

func (c *cncRouters) normalizeMetrics() float64 {
	c.Metrics.Range(func(key, value any) bool {
		c.NormLatencies = append(c.NormLatencies, value.(cncRoutersMetric))
		return true
	})
	return 0
}

func (c *cncRouters) getLatency(normLatency any) map[string]float64 {
	m := normLatency.(cncRoutersMetric)
	return map[string]float64{
		"RoutersReadyLatency": float64(m.RoutersReadyLatency),
	}
}

func (c *cncRouters) IsCompatible() bool {
	return slices.Contains(supportedCncRoutersJobTypes, c.JobConfig.JobType)
}
