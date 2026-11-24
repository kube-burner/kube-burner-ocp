#!/usr/bin/env bats
# vi: ft=bash
# shellcheck disable=SC2086,SC2164

# Every test is tagged with a `# bats test_tags=workload:<name>` comment so the
# CI can run only the tests affected by a change. The mapping between workload
# code paths and these tags lives in hack/bats_test_mappings.yml. When adding a
# new test, tag it accordingly and keep the mappings file up to date.

load helpers.bash

setup_file() {
  cd ocp
  export BATS_TEST_TIMEOUT=2700
  export ES_SERVER=${PERFSCALE_PROD_ES_SERVER:-"http://localhost:9200"}
  export ES_INDEX="kube-burner-ocp"
  trap print_events ERR
  setup-prometheus
  if [[ -z "$PERFSCALE_PROD_ES_SERVER" ]]; then
    $OCI_BIN rm -f opensearch
    $OCI_BIN network rm -f monitoring
    setup-shared-network
    setup-opensearch
  fi
  oc get ns -o name | grep preload-kube-burner | xargs -r oc delete
}

setup() {
  export UUID; UUID=$(uuidgen | tr '[:upper:]' '[:lower:]')
  export RATE="--qps=10 --burst=10"
  export INDEXING_FLAGS="--es-server=${ES_SERVER} --es-index=${ES_INDEX} --alerting=true ${RATE} --uuid=${UUID}"
}

teardown() {
  oc delete ns -l kube-burner.io/uuid="${UUID}" --ignore-not-found
}

teardown_file() {
  $OCI_BIN rm -f prometheus
  if [[ -z "$PERFSCALE_PROD_ES_SERVER" ]]; then
    $OCI_BIN rm -f opensearch
    $OCI_BIN network rm -f monitoring
  fi
}

# bats test_tags=workload:olm
@test "olmv1 benchmark" {
  run_cmd ${KUBE_BURNER_OCP} olm --log-level debug --uuid=${UUID} --iterations 2 --catalogImage registry.redhat.io/redhat/redhat-operator-index:v4.18
  # no need, the created test clustercatalog resource has been removed
  # run_cmd oc delete clustercatalog --all
}

# bats test_tags=workload:custom-workload
@test "custom-workload" {
  run_cmd ${KUBE_BURNER_OCP} init --config=custom-workload.yml --metrics-endpoint metrics-endpoints.yaml --uuid=${UUID} --set=global.gc=false
  verify_object_count namespace 1 "" kube-burner.io/job=custom-workload
  oc delete ns -l kube-burner.io/job=custom-workload
  check_metric_value jobSummary podLatencyMeasurement podLatencyQuantilesMeasurement
}

# bats test_tags=workload:node-density
@test "node-density: es-indexing=true" {
  PODS_PER_NODE=$(calculate_pods_per_node)
  echo "Using calculated pods-per-node: ${PODS_PER_NODE}"
  run_cmd ${KUBE_BURNER_OCP} node-density --pods-per-node=${PODS_PER_NODE} --pod-ready-threshold=1m ${INDEXING_FLAGS} --churn-duration=1m --churn-delay=5s
  check_metric_value etcdVersion jobSummary podLatencyMeasurement podLatencyQuantilesMeasurement
}

# bats test_tags=workload:node-density
@test "node-density-heavy: gc-metrics=true; local-indexing=true" {
  unset UUID
  PODS_PER_NODE=$(calculate_pods_per_node)
  echo "Using calculated pods-per-node: ${PODS_PER_NODE}"
  run_cmd ${KUBE_BURNER_OCP} node-density-heavy --pods-per-node=${PODS_PER_NODE} --pod-ready-threshold=1m --uuid=abcd --local-indexing --gc-metrics=true --churn-cycles=1 --churn-delay=2s
  check_file_list collected-metrics-abcd/etcdVersion.json collected-metrics-abcd/jobSummary.json collected-metrics-abcd/podLatencyMeasurement-node-density-heavy.json collected-metrics-abcd/podLatencyQuantilesMeasurement-node-density-heavy.json
}

# bats test_tags=workload:cluster-density
@test "cluster-density-ms: metrics-endpoint=true" {
  run_cmd ${KUBE_BURNER_OCP} cluster-density-ms --iterations=1 --uuid=${UUID}
}

# bats test_tags=workload:cluster-density
@test "cluster-density-v2: profile-type=both; user-metadata=true; es-indexing=true; churning=true; svcLatency=true" {
  run_cmd ${KUBE_BURNER_OCP} cluster-density-v2 --iterations=12 --churn-cycles=1 --churn-percent=25 --churn-delay=5s --profile-type=both ${INDEXING_FLAGS} --user-metadata=user-metadata.yml --service-latency --uuid=${UUID} --pprof --pprof-interval=0
  check_metric_value cpu-kubelet jobSummary podLatencyMeasurement podLatencyQuantilesMeasurement svcLatencyMeasurement svcLatencyQuantilesMeasurement etcdVersion
  ls pprof-data/cluster-density-v2/ovnkube-controller-heap/*-start.pprof pprof-data/cluster-density-v2/ovnk-control-plane-heap/*-end.pprof
}

# bats test_tags=workload:cluster-density
@test "cluster-density-v2: custom-metrics=true" {
  run_cmd ${KUBE_BURNER_OCP} cluster-density-v2 --iterations=3 --metrics-profile=custom-metrics.yml ${INDEXING_FLAGS} --uuid=${UUID}
  check_metric_value prometheusRSS jobSummary podLatencyMeasurement podLatencyQuantilesMeasurement
}

# bats test_tags=workload:node-density
@test "node-density-cni: gc=false; alerting=false" {
  # Disable gc and avoid metric indexing
  PODS_PER_NODE=$(calculate_pods_per_node)
  echo "Using calculated pods-per-node: ${PODS_PER_NODE}"
  run_cmd ${KUBE_BURNER_OCP} node-density-cni --pods-per-node=${PODS_PER_NODE} --gc=false --uuid=${UUID} --alerting=false
  oc delete ns -l kube-burner.io/uuid=${UUID} --wait=false
  trap - ERR
}

# bats test_tags=workload:cluster-density
@test "cluster-density-v2 timeout check" {
  run timeout 10s ${KUBE_BURNER_OCP} cluster-density-v2 --iterations=1 --churn-duration=5m --timeout=1s
  [ "$status" -eq 2 ]
}

# bats test_tags=workload:index
@test "index: local-indexing=true" {
  run_cmd ${KUBE_BURNER_OCP} index --uuid=${UUID} --metrics-profile "custom-metrics.yml"
}

# bats test_tags=workload:index
@test "index: embedded metrics profile" {
  # metrics.yml is not in the test directory, so it must resolve from the embedded profiles
  run_cmd ${KUBE_BURNER_OCP} index --uuid=${UUID} --metrics-profile metrics.yml
  check_file_list collected-metrics-${UUID}/jobSummary.json
}

# bats test_tags=workload:index
@test "index: metrics-endpoints=true; es-indexing=true" {
  run_cmd ${KUBE_BURNER_OCP} index --uuid="${UUID}" --metrics-endpoint metrics-endpoints.yaml --user-metadata user-metadata.yml
}

# bats test_tags=workload:network-policy
@test "networkpolicy" {
  run_cmd ${KUBE_BURNER_OCP} network-policy --iterations 2
}

# bats test_tags=workload:whereabouts
@test "whereabouts" {
  run_cmd ${KUBE_BURNER_OCP} whereabouts --iterations 2 --pod-ready-threshold=1m
}

# bats test_tags=workload:crd-scale
@test "crd-scale; alerting=false" {
  run_cmd ${KUBE_BURNER_OCP} crd-scale --iterations=2 --alerting=false
}

# bats test_tags=workload:agentic-run-density
@test "agentic-run-density" {
  # The agentic layer ships only on OCP >= 5.0 and is not part of a default install
  oc get crd agenticruns.agentic.openshift.io &> /dev/null || skip "agentic.openshift.io CRDs are not installed"
  local namespace_uid
  namespace_uid=$(oc get namespace openshift-lightspeed -o jsonpath='{.metadata.uid}')
  ${BATS_TEST_DIRNAME}/hack/deploy-mock-llm.sh --default-profile=short
  run_cmd ${KUBE_BURNER_OCP} agentic-run-density --iterations=2 --run-timeout=10m \
    --workflow=full --mock-profile=short --local-indexing ${INDEXING_FLAGS}
  check_metric_value jobSummary agenticRunLatencyMeasurement agenticRunLatencyQuantilesMeasurement
  [[ "$(oc get namespace openshift-lightspeed -o jsonpath='{.metadata.uid}')" == "${namespace_uid}" ]]
  ${BATS_TEST_DIRNAME}/hack/deploy-mock-llm.sh --delete
}

# bats test_tags=workload:krkn-crd-scale
@test "krkn-crd-scale; creates and reconciles Krkn resources" {
  if ! oc get crd krkncategories.krkn.krkn-chaos.dev >/dev/null 2>&1; then
    skip "Krkn CRDs are not installed"
  fi

  run_cmd ${KUBE_BURNER_OCP} krkn-crd-scale --iterations=1 --namespace=krkn-operator-system --gc=false --alerting=false --uuid=${UUID}
  local selector="kube-burner.io/test-name=krkn-crd-scale,kube-burner.io/uuid=${UUID}"
  verify_object_count krkncategories 5 krkn-operator-system "${selector}"
  verify_object_count krknusers 6 krkn-operator-system "${selector}"
  verify_object_count krknusergroups 8 krkn-operator-system "${selector}"
  verify_object_count krknoperatortargetproviderconfigs 3 krkn-operator-system "${selector}"
  verify_object_count secret 6 krkn-operator-system "${selector}"
  run_cmd oc delete krkncategories,krknusers,krknusergroups,krknoperatortargetproviderconfigs,secrets -n krkn-operator-system -l "${selector}" --ignore-not-found --wait=false
}

# bats test_tags=workload:krkn-crd-scale
@test "krkn-crd-scale; local metrics" {
  if ! oc get crd krkncategories.krkn.krkn-chaos.dev >/dev/null 2>&1; then
    skip "Krkn CRDs are not installed"
  fi

  run_cmd ${KUBE_BURNER_OCP} krkn-crd-scale --iterations=1 --namespace=krkn-operator-system --local-indexing --alerting=false --uuid=${UUID}
  check_nonempty_file_list \
    collected-metrics-${UUID}/jobSummary.json \
    collected-metrics-${UUID}/krknControllerReconcileTotal.json \
    collected-metrics-${UUID}/krknCRDRequestP99Seconds.json \
    collected-metrics-${UUID}/krknOperatorContainerCPUSecondsRate.json \
    collected-metrics-${UUID}/krknOperatorContainerMemoryWorkingSetBytes.json

  local selector="kube-burner.io/job=krkn-crd-scale,kube-burner.io/uuid=${UUID}"
  verify_object_count krkncategories 0 krkn-operator-system "${selector}"
  verify_object_count krknusers 0 krkn-operator-system "${selector}"
  verify_object_count krknusergroups 0 krkn-operator-system "${selector}"
  verify_object_count krknoperatortargetproviderconfigs 0 krkn-operator-system "${selector}"
  verify_object_count secret 0 krkn-operator-system "${selector}"
}

# bats test_tags=workload:virt-density
@test "virt-density" {
  run_cmd ${KUBE_BURNER_OCP} virt-density --vms-per-node=5 --vmi-ready-threshold=1m ${INDEXING_FLAGS}
  check_metric_value jobSummary vmiLatencyMeasurement vmiLatencyQuantilesMeasurement
}

# bats test_tags=workload:virt-udn-density
@test "virt-udn-l2-density" {
  run_cmd ${KUBE_BURNER_OCP} virt-udn-density --iterations 1 --layer3=false --binding-method=l2bridge --vms-per-node=2
}

# bats test_tags=workload:virt-udn-density
@test "virt-udn-l3-density" {
  run_cmd ${KUBE_BURNER_OCP} virt-udn-density --iterations 1 --vms-per-node=2
}

# bats test_tags=workload:virt-udn-density
@test "virt-cudn-l2-density" {
  run_cmd ${KUBE_BURNER_OCP} virt-cudn-density --iterations 1 --layer3=false --binding-method=l2bridge --vms-per-node=2
}

# bats test_tags=workload:udn-density-pods
@test "udn-density-l3-pods: churning=false" {
  run_cmd ${KUBE_BURNER_OCP} udn-density-pods --extract
  # Disable garbage-collection through using the config file
  sed -i 's/jobPause: 5m/jobPause: 5s/g' udn-density-pods.yml
  run_cmd ${KUBE_BURNER_OCP} udn-density-pods --iterations=2 --layer3=true
}

# bats test_tags=workload:udn-density-pods
@test "cudn-density-l3-pods: churning=false" {
  oc delete ns -l kube-burner.io/job=create-cudn-pods
  oc delete clusteruserdefinednetworks --all --ignore-not-found
  run_cmd ${KUBE_BURNER_OCP} cudn-density-pods --iterations=2 --layer3=true --uuid=${UUID} --simple=false --set=jobs.2.jobPause=5s
}

# TODO: Enable these tests when CI cluster is upgraded to latest OCP.
# The cudn-density grouped execution config waits for NetworkAllocationSucceeded=True
# on CUDNs, which requires latest OCP. The current CI cluster only sets NetworkCreated.

# @test "cudn-density-l2: gc=true" {
#   oc delete clusteruserdefinednetworks --all --ignore-not-found
#   run_cmd ${KUBE_BURNER_OCP} cudn-density --extract
#   run_cmd ${KUBE_BURNER_OCP} cudn-density --iterations=10 --namespaces-per-cudn=5 --gc=true --job-pause=0s --uuid=${UUID}
#   verify_object_count clusteruserdefinednetworks 0 "" kube-burner.io/job=cudn-density
# }

# @test "cudn-density-l2: pod-churn" {
#   oc delete clusteruserdefinednetworks --all --ignore-not-found
#   run_cmd ${KUBE_BURNER_OCP} cudn-density --extract
#   run_cmd ${KUBE_BURNER_OCP} cudn-density --iterations=10 --namespaces-per-cudn=5 --churn-percent=50 --churn-cycles=1 --churn-duration=1m --gc=true --job-pause=0s --uuid=${UUID}
#   verify_object_count clusteruserdefinednetworks 0 "" kube-burner.io/job=cudn-density
# }

# @test "cudn-density-l2: cudn-churn" {
#   oc delete clusteruserdefinednetworks --all --ignore-not-found
#   run_cmd ${KUBE_BURNER_OCP} cudn-density --extract
#   run_cmd ${KUBE_BURNER_OCP} cudn-density --iterations=10 --namespaces-per-cudn=5 --churn-mode=namespaces --churn-percent=50 --churn-cycles=1 --churn-duration=1m --gc=true --job-pause=0s --uuid=${UUID}
#   verify_object_count clusteruserdefinednetworks 0 "" kube-burner.io/job=cudn-density
# }

# @test "cudn-density-l2: incremental-load" {
#   oc delete clusteruserdefinednetworks --all --ignore-not-found
#   run_cmd ${KUBE_BURNER_OCP} cudn-density --extract
#   run_cmd ${KUBE_BURNER_OCP} cudn-density --iterations=20 --namespaces-per-cudn=5 --gc=true --job-pause=0s \
#     --incremental-step-size=10 --incremental-step-delay=5s \
#     --uuid=${UUID}
#   # Incremental framework GCs between steps -- verify nothing remains
#   verify_object_count clusteruserdefinednetworks 0 "" kube-burner.io/job=cudn-density
# }

# bats test_tags=workload:etcd-density
@test "etcd-density: annotation-churn" {
  run_cmd ${KUBE_BURNER_OCP} etcd-density annotation-churn --iterations=2 --patch-replicas=3 --patch-rounds=2 --uuid=${UUID}
}

# bats test_tags=workload:etcd-density
@test "etcd-density: db-quota-pressure" {
  run_cmd ${KUBE_BURNER_OCP} etcd-density db-quota-pressure --iterations=2 --iterations-per-namespace=1 --kb-chunks=2 --kb-size=10 --uuid=${UUID}
  # CRDs are cluster-scoped and created with cleanup: false, GC won't remove them
  oc delete crd -l kube-burner.io/job=crd-scale --ignore-not-found
}

# bats test_tags=workload:etcd-density
@test "etcd-density: event-storm" {
  run_cmd ${KUBE_BURNER_OCP} etcd-density event-storm --iterations=2 --event-iterations=5 --event-replicas=3 --storm-workers=2 --storm-delay=5 --pod-replicas=1 --uuid=${UUID}
  # The etcd-event-storm namespace is created by a background hook, not by kube-burner jobs
  oc delete ns etcd-event-storm --ignore-not-found
}

# bats test_tags=workload:etcd-density
@test "etcd-density: crashloop-flood" {
  run_cmd ${KUBE_BURNER_OCP} etcd-density crashloop-flood --iterations=1 --crashloop-replicas=3 --soak-duration=10s --uuid=${UUID}
}

# bats test_tags=workload:cluster-health
@test "cluster-health" {
  run_cmd ${KUBE_BURNER_OCP} cluster-health
}

# bats test_tags=workload:kueue-operator
@test "kueue-operator: jobs" {
  run_cmd ${KUBE_BURNER_OCP} kueue-operator-jobs --job-replicas=10 --parallelism=10 --workload-runtime=2s ${INDEXING_FLAGS}
  check_metric_value jobSummary jobLatencyMeasurement jobLatencyQuantilesMeasurement P99KueueAdmissionWaitTime
}

# bats test_tags=workload:kueue-operator
@test "kueue-operator: pods" {
  run_cmd ${KUBE_BURNER_OCP} kueue-operator-pods --pod-replicas=50 --workload-runtime=2s
}

# bats test_tags=workload:kueue-operator
@test "kueue-operator: jobs-shared" {
  run_cmd ${KUBE_BURNER_OCP} kueue-operator-jobs-shared --job-replicas=10 --iterations=2 --parallelism=5 --workload-runtime=2s
}

# bats test_tags=workload:virt-capacity-benchmark
@test "virt-capacity-benchmark" {
  local STORAGE_PARAMETER
  if [ -n "$KUBE_BURNER_OCP_STORAGE_CLASS" ]; then
    STORAGE_PARAMETER="--storage-class ${KUBE_BURNER_OCP_STORAGE_CLASS}"
  fi
  run_cmd ${KUBE_BURNER_OCP} virt-capacity-benchmark ${STORAGE_PARAMETER} --max-iterations 2  --data-volume-count 2 --vms 2 --skip-migration-job --skip-resize-job
  for iteration in 0 1; do
    check_metric_recorded ./virt-capacity-benchmark/iteration-${iteration} create-vms-${iteration} vmiLatency vmReadyLatency
    check_quantile_recorded ./virt-capacity-benchmark/iteration-${iteration} create-vms-${iteration} vmiLatency VMReady
    check_metric_recorded ./virt-capacity-benchmark/iteration-${iteration} restart-vms-${iteration} vmiLatency vmReadyLatency
    check_quantile_recorded ./virt-capacity-benchmark/iteration-${iteration} restart-vms-${iteration} vmiLatency VMReady
    check_metric_recorded ./virt-capacity-benchmark/iteration-${iteration} create-vms-${iteration} pvcLatency bindingLatency
    check_metric_recorded ./virt-capacity-benchmark/iteration-${iteration} create-vms-${iteration} dvLatency dvReadyLatency
    check_metric_recorded ./virt-capacity-benchmark/iteration-${iteration} snapshot-vms-${iteration} volumeSnapshotLatency vsReadyLatency
    done
  check_destroyed_ns virt-capacity-benchmark
}

# bats test_tags=workload:virt-parallel
@test "virt-parallel" {
  local STORAGE_PARAMETER
  if [ -n "$KUBE_BURNER_OCP_STORAGE_CLASS" ]; then
    STORAGE_PARAMETER="--storage-class ${KUBE_BURNER_OCP_STORAGE_CLASS}"
  fi
  run_cmd ${KUBE_BURNER_OCP} virt-parallel ${STORAGE_PARAMETER} --max-iterations 2 --data-volume-count 2 --initial-vms 2 --increment 2 --skip-migration-job --skip-resize-job
  for iteration in 0 1; do
    check_metric_recorded ./virt-parallel/iteration-${iteration} virt-parallel-create-vms-${iteration} vmiLatency vmReadyLatency
    check_quantile_recorded ./virt-parallel/iteration-${iteration} virt-parallel-create-vms-${iteration} vmiLatency VMReady
    check_metric_recorded ./virt-parallel/iteration-${iteration} virt-parallel-restart-vms-${iteration} vmiLatency vmReadyLatency
    check_quantile_recorded ./virt-parallel/iteration-${iteration} virt-parallel-restart-vms-${iteration} vmiLatency VMReady
    check_metric_recorded ./virt-parallel/iteration-${iteration} virt-parallel-create-vms-${iteration} pvcLatency bindingLatency
    check_metric_recorded ./virt-parallel/iteration-${iteration} virt-parallel-create-vms-${iteration} dvLatency dvReadyLatency
    check_metric_recorded ./virt-parallel/iteration-${iteration} virt-parallel-snapshot-vms-${iteration} volumeSnapshotLatency vsReadyLatency
    done
  check_destroyed_ns virt-parallel
}

# bats test_tags=workload:virt-clone
@test "virt-clone" {
  local STORAGE_PARAMETER
  if [ -n "$KUBE_BURNER_OCP_STORAGE_CLASS" ]; then
    STORAGE_PARAMETER="--storage-class ${KUBE_BURNER_OCP_STORAGE_CLASS}"
  fi
  run_cmd ${KUBE_BURNER_OCP} virt-clone ${STORAGE_PARAMETER} --access-mode RWO --iterations 2 --iteration-clones 2 --data-volume-count 1
  local jobs=("create-base-vm" "create-clone-vms")
  for job in "${jobs[@]}"; do
    check_metric_recorded ./virt-clone-results ${job} dvLatency dvReadyLatency
    check_metric_recorded ./virt-clone-results ${job} vmiLatency vmReadyLatency
    check_quantile_recorded ./virt-clone-results ${job} dvLatency Ready
    check_quantile_recorded ./virt-clone-results ${job} vmiLatency VMReady
  done
  run_cmd oc delete ns -l kube-burner.io/test-name=virt-clone
}

# bats test_tags=workload:virt-clone-multi
@test "virt-clone-multi" {
  local STORAGE_PARAMETER
  if [ -n "$KUBE_BURNER_OCP_STORAGE_CLASS" ]; then
    STORAGE_PARAMETER="--storage-class ${KUBE_BURNER_OCP_STORAGE_CLASS}"
  fi
  run_cmd ${KUBE_BURNER_OCP} virt-clone-multi ${STORAGE_PARAMETER} --namespaces 2 --iterations 1 --vms-per-iteration 2 --data-volume-count 1
  local jobs=("virt-clone-multi-create-base-vm" "virt-clone-multi-create-vms")
  for job in "${jobs[@]}"; do
    check_metric_recorded ./virt-clone-multi-results ${job} dvLatency dvReadyLatency
    check_metric_recorded ./virt-clone-multi-results ${job} vmiLatency vmReadyLatency
    check_quantile_recorded ./virt-clone-multi-results ${job} dvLatency Ready
    check_quantile_recorded ./virt-clone-multi-results ${job} vmiLatency VMReady
  done
  check_destroyed_ns virt-clone-multi
}

# bats test_tags=workload:pvc-density
@test "pvc-density" {
  run_cmd ${KUBE_BURNER_OCP} pvc-density --iterations=2
}

# bats test_tags=workload:virt-ephemeral-restart
@test "virt-ephemeral-restart" {
  local STORAGE_PARAMETER
  if [ -n "$KUBE_BURNER_OCP_STORAGE_CLASS" ]; then
    STORAGE_PARAMETER="--storage-class ${KUBE_BURNER_OCP_STORAGE_CLASS}"
  fi
  run_cmd ${KUBE_BURNER_OCP} virt-ephemeral-restart ${STORAGE_PARAMETER} --access-mode RWO --iteration-vms 2 --iterations 2
  # Delete all resources before testing results to ensure they are deleted
  run_cmd oc delete ns -l kube-burner.io/test-name=virt-ephemeral-restart

  check_metric_recorded ./virt-ephemeral-restart-results start-vms dvLatency dvReadyLatency
  check_metric_recorded ./virt-ephemeral-restart-results start-vms vmiLatency vmReadyLatency
  check_quantile_recorded ./virt-ephemeral-restart-results start-vms dvLatency Ready
  check_quantile_recorded ./virt-ephemeral-restart-results start-vms vmiLatency VMReady
}

# bats test_tags=workload:dv-clone
@test "dv-clone" {
  local STORAGE_PARAMETER
  if [ -n "$KUBE_BURNER_OCP_STORAGE_CLASS" ]; then
    STORAGE_PARAMETER="--storage-class ${KUBE_BURNER_OCP_STORAGE_CLASS}"
  fi
  run_cmd ${KUBE_BURNER_OCP} dv-clone ${STORAGE_PARAMETER} --access-mode RWO --iterations 2 --iteration-clones 2
  local jobs=("create-base-image-dv" "create-clone-dvs")
  for job in "${jobs[@]}"; do
    check_metric_recorded ./dv-clone-results ${job} dvLatency dvReadyLatency
    check_quantile_recorded ./dv-clone-results ${job} dvLatency Ready
  done
  # Clean up via the workload so snapshot finalizers are cleared - a plain "oc delete ns" hangs
  run_cmd ${KUBE_BURNER_OCP} dv-clone --cleanup
  check_destroyed_ns kube-burner.io/test-name=dv-clone
}

# bats test_tags=workload:crd-scale
@test "extract and customize crd-scale" {
  run_cmd ${KUBE_BURNER_OCP} crd-scale --extract
  # Disable garbage-collection through using the config file
  sed -i 's/gc: {{.GC}}/gc: false/g' crd-scale.yml
  run_cmd ${KUBE_BURNER_OCP} crd-scale --iterations=5
  verify_object_count crd 5 "" "kube-burner.io/job=crd-scale"
  oc delete crd -l kube-burner.io/job=crd-scale
  git clean -fd
}

# bats test_tags=workload:build-farm
@test "build-farm: basic execution with churn" {
  run_cmd ${KUBE_BURNER_OCP} build-farm \
    --job-iterations=1 \
    --iterations-per-namespace=10 \
    --churn-cycles=1 \
    --churn-percent=60 \
    --churn-delay=5s \
    --num-controllers=1 \
    --num-threads=1 \
    --metadata-iterations=1 \
    --metadata-iterations-delay=1s \
    --num-watchers=1 \
    --uuid=${UUID}
}

# bats test_tags=workload:batch-churn
@test "batch-churn: basic execution with churn" {
  cd ../../cmd/config/batch-churn
  run_cmd ${KUBE_BURNER_OCP} init \
    -c config.yml \
    --iterations=2 \
    --churn-cycles=1 \
    --churn-delay=5s \
    --set DEPLOYMENT_COUNT=2 \
    --set UNIQUE_SECRETS=1 \
    --set UNIQUE_CMS=1 \
    --set UNIQUE_KV=2 \
    --set UNIQUE_KV_LEN=8 \
    --set COMMON_SECRETS=1 \
    --set COMMON_SECRET_FILES=1 \
    --set COMMON_SECRET_FILE_SIZE=512 \
    --set COMMON_CMS=1 \
    --set COMMON_CM_SIZE=512 \
    --set ENV_VARS=0 \
    --set POD_LABELS=0 \
    --set POD_ANNOTATIONS=0 \
    --uuid=${UUID}
}

# bats test_tags=workload:batch-churn
@test "batch-churn: watcher-spam mode" {
  cd ../../cmd/config/batch-churn
  run_cmd ${KUBE_BURNER_OCP} init \
    -c config.yml \
    --iterations=1 \
    --set WATCHER_MODE=true \
    --set SECRET_WATCHERS=10 \
    --set CONFIGMAP_WATCHERS=10 \
    --set NODE_WATCHERS=5 \
    --set ENDPOINT_WATCHERS=5 \
    --set SA_WATCHERS=5 \
    --set EVENT_WATCHERS=5 \
    --set POD_WATCHERS=5 \
    --set RESOURCE_SIZE=512 \
    --set JOB_PAUSE=30s \
    --uuid=${UUID}
}

