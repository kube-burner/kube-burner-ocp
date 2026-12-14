# udn-cnc

`kube-burner-ocp udn-cnc` scale-tests ClusterNetworkConnect (CNC) — the UDN
interconnect feature — between groups of ClusterUserDefinedNetworks (CUDNs)
and measures dataplane performance across CNC-connected services.

The workload command lives in `pkg/workloads/udn-cnc.go` (registered in
`cmd/ocp.go`), its measurements in `pkg/measurements`; this folder holds the
job spec (`udn-cnc.yml`) and the object templates it renders. Run
`kube-burner-ocp udn-cnc --help` for the authoritative flag list.

## Topology

Every run creates `M = --iterations` independent groups of `S = --cudns` CUDNs
(`S` defaults to `--iterations`), one CUDN per namespace (`M * S` namespaces
total). The number of ClusterNetworkConnects per group depends on `--mode`:

| Mode | CNCs per group | Connectivity |
| --- | --- | --- |
| `pair` | `S/2` | one CNC per `(1,2), (3,4), …` pair of CUDNs (requires even `S >= 2`) |
| `mesh` | `1` | a single CNC connecting all `S` CUDNs (`S >= 2`) |
| `multiply` | `S*(S-1)/2` | full mesh: one CNC per unordered CUDN pair (`S >= 2`) |

## Pre-flight gates

Before any object is created the workload (see `pkg/workloads/helpers.go`,
covered by `cnc-ready_test.go`):

1. Enables the `NetworkConnect` feature gate on the cluster `FeatureGate`
   resource — idempotent; switches `featureSet` to `CustomNoUpgrade` (which
   cannot be reverted) and appends the gate if missing, retrying on conflict.
2. Waits until the `clusternetworkconnects.k8s.ovn.org` CRD is `Established`.
3. Waits until the `ovnkube-node` daemonset is fully rolled out (updated and
   ready on every node) so every node's network controller runs the gate.

Steps 2–3 are bounded by `--cnc-ready-timeout` (default 20m). A failure of any
gate aborts the run before creating objects.

## Job pipeline

Rendered from `udn-cnc.yml`:

1. `udn-cnc-create-namespaces` — `M*S` namespaces via `configmap.yml`,
   privileged pod-security labels and
   `k8s.ovn.org/primary-user-defined-network: ""`.
2. `udn-cnc-create-cudns` — one CUDN per namespace (`cudn.yml`); waits for
   `NetworkCreated` (and `NetworkAllocationSucceeded` on Layer3);
   `cudnLatency` measurement.
3. `udn-cnc-create-cnc` — one CNC per entry of the computed pair list
   (`cnc.yml`, driven by `PAIRS_JSON`); waits for
   `ResourceAllocationSucceeded`; `cncLatency` and `cncRouters` measurements;
   `--job-pause` afterwards for OVN-K settling.
4. `udn-cnc-workload` — per namespace: ClusterIP service (`service.yml`,
   `cnc-svc`: iperf3 5201 TCP/UDP, netserver 12865/12866, http 8080), headless
   service (`service-headless.yml`), deny-all plus CNC-allowing ingress/egress
   NetworkPolicies (`np-deny-all.yml`, `np-allow-cnc-ingress.yml`,
   `np-allow-cnc-egress.yml`), a server Deployment (`deployment-server.yml`,
   nginx) and a client Deployment (`deployment-client.yml`, iperf3 + curl
   containers, worker-only, spread across nodes, anti-affine to servers).
   Measurements: `podLatency` (P99 Ready threshold `--pod-ready-threshold`)
   and `dataplaneLatency` after a 2m pause.
5. Garbage-collection jobs (in order): delete namespaces
   (`waitForDeletion: false` — CUDN finalizers block), then CNCs, then CUDNs
   (releases NAD finalizers so the namespaces finish terminating).

## Flags

| Flag | Default | Description |
| --- | --- | --- |
| `--iterations` | — (required) | number of independent CUDN groups |
| `--cudns` | `--iterations` | CUDNs per group |
| `--mode` | `pair` | `pair`, `mesh`, or `multiply` |
| `--topology` | `Layer2` | CUDN topology: `Layer2` or `Layer3` |
| `--connectivity` | `PodNetwork,ServiceNetwork` | CNC connectivity types; must include `ServiceNetwork` |
| `--protocol` | `tcp` | dataplane protocol: `tcp`/`udp` (iperf3) or `tcp_rr` (netperf) |
| `--parallel` | `1` | parallel iperf3 streams per test (`-P`) |
| `--duration` | `10` | iperf3 duration in seconds per packet size (`-t`) |
| `--reverse` | `false` | iperf3 reverse mode, server→client (`-R`, TCP only) |
| `--pod-ready-threshold` | `2m` | podLatency P99 Ready threshold |
| `--job-pause` | `1m` | pause after CNC creation |
| `--cnc-ready-timeout` | `20m` | bound for the pre-flight gates and `cncRouters` |
| `--pprof` / `--pprof-interval` | `false` / `0` | pprof collection for ovnkube components |
| `--metrics-profile` | `metrics.yml` | metrics profiles to use |

Example:

```sh
kube-burner-ocp udn-cnc --iterations 50 --cudns 10 --mode multiply \
  --topology Layer2 --protocol tcp --pod-ready-threshold 2m \
  --es-server "$ES_SERVER" --local-indexing
```

## Measurements

Implemented in `pkg/measurements`; wired to the jobs above.

| Name | File | What it measures |
| --- | --- | --- |
| `cudnLatency` | `cudn-latency.go` | CUDN creation → `NetworkCreated`; on Layer3 also → `NetworkAllocationSucceeded` (per-node subnet allocation; Layer2 allocates at controller init, so it is skipped) |
| `cncLatency` | `cnc-latency.go` | CNC creation → `Accepted` condition, plus quantiles |
| `cncRouters` | `cnc-routers.go` | gate: execs `ovn-nbctl` in every `ovnkube-node` pod and fails the job unless each pod's OVN northbound DB contains one connect router per CNC created by the job; bounded by `--cnc-ready-timeout` |
| `dataplaneLatency` | `dataplane-latency.go` | execs into the `iperf3-client` container of each client pod: iperf3 TCP (4K/64K/1M) or UDP (64/512/1400 byte packets) for `--duration` s with `--parallel` streams (and `-R` reverse, TCP only), or netperf `TCP_RR` with request/response sizes 1/1, 512/512, 8192/8192 bytes; per-pair metrics plus quantiles |

The dataplane knobs (`UDNCNCMode`, `UDNCNCMeshSize`, `UDNCNCProtocol`,
`UDNCNCParallelStreams`, `UDNCNCDuration`, `UDNCNCReverse`, …) are package
variables in `pkg/measurements` set by the workload before `RunWorkload`.
`cmd/config/metrics-profiles/metrics.yml` (the default profile) additionally
gains an `etcdStorageObjects` metric
(`topk(20, max by (resource) (apiserver_storage_objects))`).

## Related scripts

- `hack/enable-network-connect.sh` — manual pre-flight: enable the feature
  gate → CRD `Established` → `clusteroperator/network` Available.
- `hack/delete-udn-cnc-namespaces.sh` — batch-deletes `udn-cnc-*` namespaces
  (10 at a time, waiting for each batch to terminate).
- `utils/run-cnc-dataplane.sh` — repeats a run N times (retrying failures),
  tees each attempt to `run-<timestamp>.log` and indexes every attempt's
  `collected-metrics-<uuid>/` into Elasticsearch.
- `utils/index.sh` — indexes one local run into ES from
  `collected-metrics-<uuid>/jobSummary.json`; works after the cluster is gone.

## Baseline

`../cnc-dataplane/` runs the same dataplane tests over the default cluster
network (no UDNs/CUDNs/CNCs) for overhead comparison.
