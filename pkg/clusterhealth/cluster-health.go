// Copyright 2024 The Kube-burner Authors.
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

package clusterhealth

import (
	"context"
	"fmt"
	"os"

	ocpmetadata "github.com/cloud-bulldozer/go-commons/v2/ocp-metadata"
	"github.com/kube-burner/kube-burner/v2/pkg/config"
	"github.com/kube-burner/kube-burner/v2/pkg/util"
	v1 "github.com/openshift/api/config/v1"
	"github.com/openshift/client-go/config/clientset/versioned"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// cluster health check
func ClusterHealth() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cluster-health",
		Short: "Checks for ocp cluster health",
		Run: func(cmd *cobra.Command, args []string) {
			ClusterHealthCheck(false, detectMicroShift())
		},
	}
	return cmd
}

func detectMicroShift() bool {
	kubeClientProvider := config.NewKubeClientProvider("", "")
	_, restConfig := kubeClientProvider.ClientSet(0, 0)
	metadataAgent, err := ocpmetadata.NewMetadata(restConfig)
	if err != nil {
		log.Warnf("error creating metadata agent for health-check detection: %v", err)
		return false
	}
	clusterInfo, err := metadataAgent.GetClusterInfo()
	if err != nil {
		log.Warnf("error detecting cluster type for health-check behavior: %v", err)
		return false
	}
	return clusterInfo.Metadata.MicroShift
}

func ClusterHealthCheck(ignoreHealthCheck bool, microShift bool) {
	log.Infof("❤️ Checking for Cluster Health")
	kubeClientProvider := config.NewKubeClientProvider("", "")
	clientSet, restConfig := kubeClientProvider.ClientSet(0, 0)
	if microShift {
		log.Infof("MicroShift detected; skipping ClusterOperator health checks")
		checkVanillaClusterHealth(clientSet, ignoreHealthCheck)
		return
	}
	// KinD and other upstream Kubernetes clusters do not expose the
	// config.openshift.io API. The OpenShift client can be constructed from a
	// Kubernetes REST config, but listing ClusterOperators then exits the
	// process when that API is absent. Run only the generic Kubernetes health
	// check on those clusters.
	if !hasOpenShiftAPI(clientSet) {
		log.Infof("OpenShift API not detected; skipping ClusterOperator health checks")
		checkVanillaClusterHealth(clientSet, ignoreHealthCheck)
		return
	}
	openshiftClientset, err := versioned.NewForConfig(restConfig)
	if err != nil {
		log.Fatalf("error creating OpenShift clientset: %v", err)
	}
	if util.ClusterHealthyVanillaK8s(clientSet) && isClusterHealthy(clientSet, openshiftClientset) {
		log.Infof("Cluster is Healthy")
	} else {
		if ignoreHealthCheck {
			log.Warn("Cluster is Unhealthy, continuing execution")
		} else {
			log.Fatal("Cluster is Unhealthy")
		}
	}
}

func checkVanillaClusterHealth(clientset kubernetes.Interface, ignoreHealthCheck bool) {
	if util.ClusterHealthyVanillaK8s(clientset) {
		log.Infof("Cluster is Healthy")
	} else if ignoreHealthCheck {
		log.Warn("Cluster is Unhealthy, continuing execution")
	} else {
		log.Fatal("Cluster is Unhealthy")
	}
}

func hasOpenShiftAPI(clientset kubernetes.Interface) bool {
	groups, err := clientset.Discovery().ServerGroups()
	if err != nil {
		// Preserve the existing strict behavior when API discovery itself fails;
		// the caller will surface the more specific OpenShift client error.
		log.Warnf("error discovering API groups: %v", err)
		return true
	}
	for _, group := range groups.Groups {
		if group.Name == "config.openshift.io" {
			return true
		}
	}
	return false
}

func isClusterHealthy(clientset kubernetes.Interface, openshiftClientset *versioned.Clientset) bool {
	var isHealthy = true
	operators, err := openshiftClientset.ConfigV1().ClusterOperators().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		log.Errorf("Error retrieving Cluster Operators: %v", err)
		os.Exit(1)
	}

	for _, operator := range operators.Items {
		// Check availability conditions
		for _, condition := range operator.Status.Conditions {
			if condition.Type == v1.OperatorAvailable && condition.Status != v1.ConditionTrue {
				isHealthy = false
				log.Errorf("cluster Operator: %s, Condition: %s, Status: %v, Reason: %s", operator.Name, condition.Type, condition.Status, condition.Reason)
			}
		}
	}
	// Rosa osd-cluster-ready check
	job, err := clientset.BatchV1().Jobs("openshift-monitoring").Get(context.TODO(), "osd-cluster-ready", metav1.GetOptions{})
	if err != nil {
		if kerrors.IsNotFound(err) {
			return isHealthy
		}
		log.Errorf("Error getting job/osd-cluster-ready in namespace openshift-monitoring: %v", err)
		isHealthy = false
	} else {
		log.Infof("Checking for status of rosa job/osd-cluster-ready in namespace openshift-monitoring")
		for _, condition := range job.Status.Conditions {
			if condition.Type == "Complete" && condition.Status != "True" { //nolint:goconst
				isHealthy = false
				log.Errorf("job: %s, Condition: %s, Status: %s, Reason: %s", job.Name, condition.Type, condition.Status, condition.Reason)
			}
		}
	}
	return isHealthy
}

func IsClusterImageRegistryAvailable(clientset kubernetes.Interface) error {
	deployment, err := clientset.AppsV1().Deployments("openshift-image-registry").Get(context.TODO(), "image-registry", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("error getting deployment: %v", err)
	}
	if deployment.Status.AvailableReplicas > 0 {
		log.Debugf("Deployment image-registry in namespace openshift-image-registry is available with %d replicas", deployment.Status.AvailableReplicas)
		return nil
	}
	return fmt.Errorf("deployment image-registry in namespace openshift-image-registry doesn't have available replicas")
}

func IsOLMv1Enabled(clientset kubernetes.Interface) error {
	deployment, err := clientset.AppsV1().Deployments("openshift-catalogd").Get(context.TODO(), "catalogd-controller-manager", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("error getting deployment: %v", err)
	}
	if deployment.Status.AvailableReplicas > 0 {
		log.Debugf("Deployment catalogd-controller-manager in namespace openshift-catalogd is available with %d replicas", deployment.Status.AvailableReplicas)
		return nil
	}
	return fmt.Errorf("deployment catalogd-controller-manager in namespace openshift-catalogd doesn't have available replicas")
}
