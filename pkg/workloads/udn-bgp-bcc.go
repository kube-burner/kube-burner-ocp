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

package workloads

import (
	"context"
	"fmt"
	"os"
	"time"

	kubeburnermeasurements "github.com/kube-burner/kube-burner/v2/pkg/measurements"
	"github.com/kube-burner/kube-burner/v2/pkg/workloads"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kube-burner/kube-burner-ocp/pkg/measurements"
	"github.com/kube-burner/kube-burner-ocp/pkg/utils"
)

// bccCleanupSelector selects the resources cleanupBCCResources deletes: only those created by this
// workload's jobs (see udn-bgp-bcc.yml), so that other kube-burner workloads' leftovers are kept.
const bccCleanupSelector = "kube-burner.io/job in (udn-bgp-bcc-create-namespaces,udn-bgp-bcc-create-bgp-routing)"

// cleanupBCCResources deletes BGP Cloud Connector resources in the correct order:
// 1. BGPRouting CRs (automatically cleans up their managed CUDNs via finalizers and withdraws routes)
// 2. Namespaces (cascade deletes pods and other namespaced resources)
func cleanupBCCResources(ctx context.Context, labelSelector string) {
	log.Infof("Cleaning up BGPRouting CRs with label: %s", labelSelector)
	bgpRoutings := getK8SConnector().DynamicClient().Resource(measurements.BGPRoutingGVR)
	if err := bgpRoutings.DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{LabelSelector: labelSelector}); err != nil {
		log.Warnf("Error deleting BGPRouting CRs: %v", err)
	}

	// Wait for BGPRouting finalizers to clean up CUDNs and for BGP routes to be withdrawn
	time.Sleep(10 * time.Second)

	log.Infof("Cleaning up namespaces with label: %s", labelSelector)
	cleanupTestNamespaces(ctx, labelSelector)
}

// NewUdnBgpBCC creates the BGP Cloud Connector variant of the udn-bgp workload.
// It supports AWS VPC Route Server and GCP Cloud Router.
func NewUdnBgpBCC(wh *workloads.WorkloadHelper, variant string) *cobra.Command {
	var (
		iterations      int
		metricsProfiles []string
		cloudProvider   string

		// How pods are probed for reachability (T5), and the spacing between probes of a pod that has not answered yet
		pingProtocolFlag string
		pingProtocol     measurements.PingProtocol
		pingIntervalMs   int

		// AWS-specific settings
		awsRegion        string
		awsRouteServerID string
		awsVpcID         string

		// GCP-specific settings
		gcpProject     string
		gcpRegion      string
		gcpCloudRouter string
		gcpAPIQPS      float64

		// Peer removal for convergence testing (T6) on AWS and GCP: the node stops peering with the cloud router
		enablePeerRemoval   bool
		peerRemovalDelayS   int
		peerRemovalSelector string            // overrides the BGPCloudConfiguration's routerNodeSelector
		routerNodeSelector  map[string]string // resolved in PreRunE

		// Created and validated once in PreRunE, then shared with the measurement
		routeProvider utils.BCCRouteServerProvider

		rc int
	)
	cmd := &cobra.Command{
		Use:   variant,
		Short: fmt.Sprintf("Runs %v workload", variant),
		PreRunE: func(cmd *cobra.Command, args []string) error {
			// Validate here rather than in the measurement: kube-burner only logs a measurement that fails
			// to start and runs the workload anyway, which would leave the run without latency data.
			// Everything is validated before the cleanup, so a configuration error deletes nothing.
			// Each case assigns routeProvider only on success: assigning a constructor's nil *Provider
			// to the interface directly would make routeProvider non-nil.
			if pingIntervalMs <= 0 {
				return fmt.Errorf("--ping-interval must be a positive number of milliseconds, got %d", pingIntervalMs)
			}
			if peerRemovalDelayS < 0 {
				return fmt.Errorf("--peer-removal-delay must not be negative, got %d", peerRemovalDelayS)
			}
			var err error
			if pingProtocol, err = measurements.ParsePingProtocol(pingProtocolFlag); err != nil {
				return fmt.Errorf("invalid --ping-protocol: %w", err)
			}
			switch cloudProvider {
			case "aws":
				if awsRouteServerID == "" || awsRegion == "" || awsVpcID == "" {
					return fmt.Errorf("--aws-route-server-id, --aws-region, and --aws-vpc-id are required")
				}
				provider, err := utils.NewAWSRouteServerProvider(awsRegion, awsRouteServerID, awsVpcID)
				if err != nil {
					return fmt.Errorf("invalid AWS configuration (check credentials, aws-region, aws-route-server-id, and aws-vpc-id): %w", err)
				}
				routeProvider = provider
			case "gcp":
				if gcpProject == "" || gcpRegion == "" || gcpCloudRouter == "" {
					return fmt.Errorf("--gcp-project, --gcp-region, and --gcp-cloud-router are required")
				}
				provider, err := utils.NewGCPCloudRouterProvider(gcpProject, gcpRegion, gcpCloudRouter, gcpAPIQPS)
				if err != nil {
					return fmt.Errorf("invalid GCP configuration (check credentials, project, region, and Cloud Router name): %w", err)
				}
				routeProvider = provider
			default:
				return fmt.Errorf("unsupported cloud provider: %s (must be aws or gcp)", cloudProvider)
			}
			if err := utils.ValidateConnectivity(cloudProvider, routeProvider); err != nil {
				return err
			}

			if enablePeerRemoval {
				connector := getK8SConnector()
				routerNodeSelector, err = measurements.ResolveRouterNodeSelector(context.Background(), connector.DynamicClient(), connector.ClientSet(), peerRemovalSelector)
				if err != nil {
					return err
				}
			}

			// Clean up resources from previous runs in the correct order. The measurement resets the
			// provider's route sightings, so routes still being withdrawn here do not affect it.
			cleanupBCCResources(context.Background(), bccCleanupSelector)
			return nil
		},
		Run: func(cmd *cobra.Command, args []string) {
			setMetrics(cmd, metricsProfiles)
			AdditionalVars["JOB_ITERATIONS"] = iterations
			// pod.yml only adds the udp-echo container when pods are probed over UDP
			AdditionalVars["PING_PROTOCOL"] = string(pingProtocol)

			wh.SetMeasurements(map[string]kubeburnermeasurements.NewMeasurementFactory{
				"raLatencyBCC": measurements.NewRaLatencyBCCMeasurementFactory(routeProvider, time.Duration(pingIntervalMs)*time.Millisecond, pingProtocol, enablePeerRemoval, time.Duration(peerRemovalDelayS)*time.Second, routerNodeSelector),
			})
			rc = RunWorkload(cmd, wh, cmd.Name()+".yml")
		},
		PostRun: func(cmd *cobra.Command, args []string) {
			// Clean up resources if GC is enabled
			if SetVars["GC"] == "true" {
				cleanupBCCResources(context.Background(), bccCleanupSelector)
			}
			os.Exit(rc)
		},
	}
	cmd.Flags().IntVar(&iterations, "iterations", 10, fmt.Sprintf("%v iterations", variant))
	cmd.Flags().StringVar(&pingProtocolFlag, "ping-protocol", string(measurements.PingICMP), "Protocol used to probe each pod's reachability (T5): icmp (ICMP echo) or udp (UDP echo to port 9999, adds a udp-echo container to the pods)")
	cmd.Flags().IntVar(&pingIntervalMs, "ping-interval", 100, "Optional: milliseconds between probes of a pod that has not answered yet (T5, T6). Probes run on a fixed schedule, but an unanswered probe waits 1s, so an unreachable pod is probed about once per second")
	cmd.Flags().StringSliceVar(&metricsProfiles, "metrics-profile", []string{"metrics.yml"}, "Comma separated list of metrics profiles to use")
	cmd.Flags().StringVar(&cloudProvider, "cloud-provider", "aws", "Cloud provider: aws or gcp")
	cmd.Flags().BoolVar(&enablePeerRemoval, "enable-peer-removal", false, "After every pod's T5 probes ended, remove the router node label from one node, so it stops peering with the AWS Route Server or GCP Cloud Router, and measure until every pod that answered T5 answers again (T6). Pods that never answered T5 are left out. The label is not restored")
	cmd.Flags().StringVar(&peerRemovalSelector, "peer-removal-selector", "", "Labels of the BGP router nodes for --enable-peer-removal, as key=value[,key=value]. Default: spec.routerNodeSelector of the BGPCloudConfiguration named cluster, or bgp-router=true if it cannot be read")
	cmd.Flags().IntVar(&peerRemovalDelayS, "peer-removal-delay", 30, "Seconds to wait, once every pod's T5 probes ended, before removing a BGP peer (only used with --enable-peer-removal)")

	// AWS-specific flags
	cmd.Flags().StringVar(&awsRegion, "aws-region", "", "[AWS] AWS region containing the Route Server")
	cmd.Flags().StringVar(&awsRouteServerID, "aws-route-server-id", "", "[AWS] AWS Route Server ID")
	cmd.Flags().StringVar(&awsVpcID, "aws-vpc-id", "", "[AWS] AWS VPC ID for route table verification (T3/T3.5 measurement)")

	// GCP-specific flags
	cmd.Flags().StringVar(&gcpProject, "gcp-project", "", "[GCP] GCP project ID of the Cloud Router")
	cmd.Flags().StringVar(&gcpRegion, "gcp-region", "", "[GCP] GCP region of the Cloud Router")
	cmd.Flags().StringVar(&gcpCloudRouter, "gcp-cloud-router", "", "[GCP] Cloud Router name (peering with the cluster nodes as NCC router appliances)")
	cmd.Flags().Float64Var(&gcpAPIQPS, "gcp-api-qps", 10, "[GCP] Maximum Compute API requests per second, shared by all BGP session and route status polls")
	return cmd
}
