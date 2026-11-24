// Copyright 2026 The Kube-burner Authors.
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
	"os"
	"strconv"
	"time"

	uid "github.com/google/uuid"
	"github.com/kube-burner/kube-burner/v2/pkg/config"
	"github.com/kube-burner/kube-burner/v2/pkg/workloads"
	"github.com/spf13/cobra"
	"golang.org/x/crypto/bcrypt"
)

func generateKrknPasswordHash() (string, error) {
	// The Krkn operator expects a bcrypt hash in the password Secret. Generate
	// the one-time fixture password in memory and only pass its hash to the
	// rendered Secret; the plaintext is never placed in the workload config or
	// logged.
	password := uid.NewString()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

// NewKrknCrdScale holds the Krkn CRD scale workload.
func NewKrknCrdScale(wh *workloads.WorkloadHelper) *cobra.Command {
	var iterations, churnCycles, churnPercent int
	var categoryReplicas, userReplicas, userGroupReplicas, providerConfigReplicas int
	var namespace, churnMode, deletionStrategy string
	var churnDelay, churnDuration time.Duration
	var reconcileP99Threshold time.Duration
	var waitForConvergence bool
	var metricsProfiles []string
	var rc int

	cmd := &cobra.Command{
		Use:          "krkn-crd-scale",
		Short:        "Runs the Krkn operator CRD scale workload",
		SilenceUsage: true,
		Run: func(cmd *cobra.Command, args []string) {
			passwordHash, err := generateKrknPasswordHash()
			if err != nil {
				cmd.PrintErrf("failed to generate Krkn fixture password hash: %v\n", err)
				rc = 1
				return
			}
			setMetrics(cmd, metricsProfiles)
			_ = os.Setenv("NAMESPACE", namespace)
			_ = os.Setenv("RECONCILE_P99_THRESHOLD", strconv.FormatFloat(reconcileP99Threshold.Seconds(), 'f', -1, 64))
			AdditionalVars["JOB_ITERATIONS"] = iterations
			AdditionalVars["NAMESPACE"] = namespace
			AdditionalVars["CATEGORY_REPLICAS"] = categoryReplicas
			AdditionalVars["USER_REPLICAS"] = userReplicas
			AdditionalVars["USER_GROUP_REPLICAS"] = userGroupReplicas
			AdditionalVars["PROVIDER_CONFIG_REPLICAS"] = providerConfigReplicas
			AdditionalVars["PASSWORD_HASH"] = passwordHash
			AdditionalVars["CHURN_CYCLES"] = churnCycles
			AdditionalVars["CHURN_DURATION"] = churnDuration
			AdditionalVars["CHURN_DELAY"] = churnDelay
			AdditionalVars["CHURN_PERCENT"] = churnPercent
			AdditionalVars["CHURN_MODE"] = churnMode
			AdditionalVars["DELETION_STRATEGY"] = deletionStrategy
			AdditionalVars["WAIT_FOR_CONVERGENCE"] = waitForConvergence
			AdditionalVars["RECONCILE_P99_THRESHOLD"] = reconcileP99Threshold.Seconds()
			if alerts, ok := AdditionalVars["ALERTS"].(string); ok && alerts != "" {
				AdditionalVars["ALERTS"] = "krkn-operator-alerts.yml"
			}

			rc = RunWorkload(cmd, wh, cmd.Name()+".yml")
		},
		PostRun: func(cmd *cobra.Command, args []string) {
			os.Exit(rc)
		},
	}

	cmd.Flags().IntVar(&iterations, "iterations", 0, "Number of Krkn object bundles to create")
	cmd.Flags().StringVar(&namespace, "namespace", "krkn-operator-system", "Namespace for Krkn resources and operator metrics")
	cmd.Flags().IntVar(&categoryReplicas, "category-replicas", 5, "Number of KrknCategory replicas per iteration")
	cmd.Flags().IntVar(&userReplicas, "user-replicas", 6, "Number of KrknUser (and password Secret) replicas per iteration")
	cmd.Flags().IntVar(&userGroupReplicas, "user-group-replicas", 8, "Number of KrknUserGroup replicas per iteration")
	cmd.Flags().IntVar(&providerConfigReplicas, "provider-config-replicas", 3, "Number of KrknOperatorTargetProviderConfig replicas per iteration")
	cmd.Flags().IntVar(&churnCycles, "churn-cycles", 0, "Churn cycles to execute")
	cmd.Flags().DurationVar(&churnDuration, "churn-duration", 0, "Churn duration")
	cmd.Flags().DurationVar(&churnDelay, "churn-delay", 2*time.Minute, "Time to wait between churn cycles")
	cmd.Flags().IntVar(&churnPercent, "churn-percent", 10, "Percentage of job iterations to churn each round")
	cmd.Flags().StringVar(&churnMode, "churn-mode", "objects", "Churn individual objects; namespace churn is intentionally not the default for this workload")
	cmd.Flags().StringVar(&deletionStrategy, "deletion-strategy", config.DefaultDeletionStrategy, "Garbage-collection deletion mode")
	cmd.Flags().BoolVar(&waitForConvergence, "wait-for-convergence", false, "Wait for provider configuration resources to reach Completed; requires active providers")
	cmd.Flags().DurationVar(&reconcileP99Threshold, "reconcile-p99-threshold", 2*time.Second, "Warning threshold for p99 Krkn controller reconciliation latency")
	cmd.Flags().StringSliceVar(&metricsProfiles, "metrics-profile", []string{"krkn-operator-metrics.yml", "metrics.yml"}, "Comma separated list of metrics profiles to use")
	_ = cmd.MarkFlagRequired("iterations")
	return cmd
}
