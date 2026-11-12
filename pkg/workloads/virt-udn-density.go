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

package workloads

import (
	"fmt"
	"os"
	"time"

	"github.com/cloud-bulldozer/go-commons/v2/ssh"
	"github.com/cloud-bulldozer/go-commons/v2/virtctl"
	"github.com/kube-burner/kube-burner/v2/pkg/config"
	"github.com/kube-burner/kube-burner/v2/pkg/workloads"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
)

var (
	virtUDNDensityNamespaceLabelSelector  = fmt.Sprintf("%s=%s", kubeBurnerTestNameLabelKey, "virt-udn-density")
	virtCUDNDensityNamespaceLabelSelector = fmt.Sprintf("%s=%s", kubeBurnerTestNameLabelKey, "virt-cudn-density")
)

const (
	virtUDNDensityTmpDirPattern  = "kube-burner-virt-udn-density-*"
	virtUDNDensitySSHKeyFileName = "ssh"
)

// Returns virt-density workload
func NewVirtUDNDensity(wh *workloads.WorkloadHelper, variant string) *cobra.Command {
	var iterations, vmsPerNode int
	var vmiRunningThreshold, pprofInterval time.Duration
	var metricsProfiles []string
	var churnPercent, churnCycles int
	var l3, pprof, sshCheck bool
	var churnDelay, churnDuration time.Duration
	var deletionStrategy, vmImage, preloadImage, bindingMethod, churnMode, vmCPU, vmMemory, selector string
	var cleanup bool
	var sshKeyPairPath string
	var rc int
	cmd := &cobra.Command{
		Use:          variant,
		Short:        fmt.Sprintf("Runs %v workload", variant),
		SilenceUsage: true,
		PreRun: func(cmd *cobra.Command, args []string) {
			if sshCheck && !virtctl.IsInstalled() {
				log.Fatalf("Failed to run virtctl. Check that it is installed, in PATH and working")
			}
		},
		Run: func(cmd *cobra.Command, args []string) {
			if cleanup {
				log.Infof("Cleaning up all the resources from the previous run")
				if variant == "virt-cudn-density" {
					cleanupTestNamespaces(cmd.Context(), virtCUDNDensityNamespaceLabelSelector)
				} else {
					cleanupTestNamespaces(cmd.Context(), virtUDNDensityNamespaceLabelSelector)
				}
				return
			}
			var err error
			if bindingMethod != "passt" && bindingMethod != "l2bridge" {
				fmt.Println("Invalid value for --binding-method. Allowed values are 'passt' or 'l2bridge'.")
				os.Exit(1)
			}
			var privateKeyPath, publicKeyPath string
			if sshCheck {
				privateKeyPath, publicKeyPath, err = ssh.GenerateSSHKeyPair(sshKeyPairPath, virtUDNDensityTmpDirPattern, virtUDNDensitySSHKeyFileName)
				if err != nil {
					log.Fatalf("Failed to generate SSH keys for the test - %v", err)
				}
				AdditionalVars["SSH_PRIVATE_KEY"] = privateKeyPath
				AdditionalVars["SSH_PUBLIC_KEY"] = publicKeyPath
			}
			setMetrics(cmd, metricsProfiles)

			totalVMs := clusterMetadata.WorkerNodesCount * vmsPerNode
			vmsPerUdn := totalVMs/iterations - 1 // -1 because there is always one server vm per udn

			if vmsPerUdn < 1 {
				log.Warn("Nb of total client VMs to deploy is less than the number of UDNs, only the server VM will be deployed")
				AdditionalVars["VMS_PER_ITERATION"] = 0
			}

			AdditionalVars["PRELOAD_IMAGE"] = preloadImage
			AdditionalVars["CHURN_CYCLES"] = churnCycles
			AdditionalVars["CHURN_DURATION"] = churnDuration
			AdditionalVars["CHURN_DELAY"] = churnDelay
			AdditionalVars["CHURN_PERCENT"] = churnPercent
			AdditionalVars["CHURN_MODE"] = churnMode
			AdditionalVars["DELETION_STRATEGY"] = deletionStrategy
			AdditionalVars["JOB_ITERATIONS"] = iterations
			AdditionalVars["VMS_PER_ITERATION"] = vmsPerUdn
			AdditionalVars["VMI_RUNNING_THRESHOLD"] = vmiRunningThreshold
			AdditionalVars["VM_IMAGE"] = vmImage
			AdditionalVars["VM_CPU"] = vmCPU
			AdditionalVars["VM_MEMORY"] = vmMemory
			AdditionalVars["UDN_BINDING_METHOD"] = bindingMethod
			AdditionalVars["ENABLE_LAYER_3"] = l3
			AdditionalVars["PPROF"] = pprof
			AdditionalVars["PPROF_INTERVAL"] = pprofInterval.String()
			nodeSelectorJSON, err := buildNodeSelectorJSON(selector)
			if err != nil {
				log.Fatal(err.Error())
			}
			AdditionalVars["NODE_SELECTOR"] = nodeSelectorJSON
			AdditionalVars["PRELOAD_NODE_LABELS"] = getNodeLabelsJSON(selector)
			AdditionalVars["SSH_CHECK"] = sshCheck

			if l3 {
				log.Info("Layer 3 is enabled")
				AddVirtMetadata(wh, vmImage, "layer3", bindingMethod)
			} else {
				log.Info("Layer 2 is enabled")
				AddVirtMetadata(wh, vmImage, "layer2", bindingMethod)
			}
			rc = RunWorkload(cmd, wh, variant+".yml")
		},
		PostRun: func(cmd *cobra.Command, args []string) {
			os.Exit(rc)
		},
	}
	cmd.Flags().BoolVar(&l3, "layer3", false, "Enable Layer3 UDN instead of Layer2, default: false - layer2 enabled")
	cmd.Flags().IntVar(&churnCycles, "churn-cycles", 0, "Churn cycles to execute")
	cmd.Flags().StringVar(&vmImage, "vm-image", "quay.io/openshift-cnv/qe-cnv-tests-fedora:40", "Vm Image to be deployed")
	cmd.Flags().StringVar(&preloadImage, "preload-image", "quay.io/cloud-bulldozer/curl:latest", "Container image for UDN network pre-load DaemonSet")
	cmd.Flags().StringVar(&vmCPU, "vm-cpu", "1", "Number of CPU cores for the VM")
	cmd.Flags().StringVar(&vmMemory, "vm-memory", "1Gi", "Amount of memory for the VM")
	cmd.Flags().StringVar(&bindingMethod, "binding-method", "l2bridge", "Binding method for the VM UDN network interface - acceptable values: 'l2bridge' | 'passt'")
	cmd.Flags().DurationVar(&churnDuration, "churn-duration", 0, "Churn duration")
	cmd.Flags().DurationVar(&churnDelay, "churn-delay", 2*time.Minute, "Time to wait between each churn")
	cmd.Flags().IntVar(&churnPercent, "churn-percent", 10, "Percentage of job iterations that kube-burner will churn each round")
	cmd.Flags().StringVar(&churnMode, "churn-mode", string(config.ChurnNamespaces), "Either namespaces, to churn entire namespaces or objects, to churn individual objects")
	cmd.Flags().StringVar(&deletionStrategy, "deletion-strategy", config.DefaultDeletionStrategy, "GC deletion mode, default deletes entire namespaces and gvr deletes objects within namespaces before deleting the parent namespace")
	cmd.Flags().IntVar(&iterations, "iterations", 1, "Job iterations, (One UDN will be created per iteration)")
	cmd.Flags().IntVar(&vmsPerNode, "vms-per-node", 50, "VMs per node")
	cmd.Flags().DurationVar(&vmiRunningThreshold, "vmi-ready-threshold", 0, "VMI ready timeout threshold")
	cmd.Flags().BoolVar(&pprof, "pprof", false, "Enable pprof collection")
	cmd.Flags().BoolVar(&sshCheck, "ssh-check", false, "Enable SSH check for the VM")
	cmd.Flags().StringVar(&sshKeyPairPath, "ssh-key-path", "", "Path to save the generated SSH keys (only used with --ssh-check)")
	cmd.Flags().DurationVar(&pprofInterval, "pprof-interval", 0, "Interval between pprof collections")
	cmd.Flags().StringSliceVar(&metricsProfiles, "metrics-profile", []string{"metrics.yml"}, "Comma separated list of metrics profiles to use")
	cmd.Flags().StringVar(&selector, "selector", WorkerNodeSelector, "Node selector")
	cmd.Flags().BoolVar(&cleanup, "cleanup", false, "Cleanup resources created by previous runs")
	if variant == "virt-cudn-density" {
		cmd.Annotations = map[string]string{"configDir": "virt-udn-density"}
	}
	return cmd
}
