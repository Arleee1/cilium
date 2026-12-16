<!-- This file was not reviewed by a human before submission -->
<!-- SPDX-License-Identifier: Apache-2.0 -->
<!-- Copyright Authors of Cilium -->

# Cilium-managed ztunnel benchmarks

This standalone Python 3 harness measures matched unenrolled direct traffic and
namespace-enrolled mTLS traffic using the real Cilium ztunnel data path. It does
not install Cilium, a CA, a sidecar, or infrastructure. Planning is offline by
default. The initial HTTP slice uses Fortio `/echo?size=1024`:

| Profile | Offered load per lane |
| --- | --- |
| `latency/c1-50qps` | 50 QPS, 1 connection, uniform, no catch-up |
| `rate/q1000` | 1000 QPS, 32 connections |
| `churn/new-conn-200qps` | 200 QPS, 8 connections, no keep-alive |

Each trial requests p50, p90, p99 and p99.9 with 0.0001-second histogram
resolution and a 10-second request timeout. Direct and mTLS trials use identical
fixtures, placements, image, resources, duration and arguments except namespace
enrollment and fresh pod identities. New client/server pods are created for
every path, profile, topology and repetition; churn never reuses a client across
destinations. No trials use host networking.

## Offline use

Run from the repository root with Python 3. No third-party Python dependencies
are needed. A Fortio image is explicit so the operator can choose and pin a
reviewed version. Offline examples do not pull that image or invoke kubectl.

```sh
python3 contrib/testing/ztunnel-bench/bench.py \
  --nodes node-a node-b --image fortio/fortio:YOUR_REVIEWED_VERSION
python3 -m unittest discover -s contrib/testing/ztunnel-bench -p 'test_*.py'
```

The JSON plan includes placements, manifests, commands, maximum fixture pods,
maximum connection concurrency, and total configured measured load time
(excluding setup, warmup, request completion, evidence collection and cleanup). Single-lane runs
are the default. These alternate offline layouts are separate from the paired
live matrix below:

```sh
python3 contrib/testing/ztunnel-bench/bench.py \
  --nodes node-a node-b node-c --image fortio/fortio:YOUR_REVIEWED_VERSION \
  --layout spread --lanes 3 --allow-concurrency
python3 contrib/testing/ztunnel-bench/bench.py \
  --nodes node-a node-b --image fortio/fortio:YOUR_REVIEWED_VERSION \
  --layout concentrate --lanes 4 --allow-concurrency
```

`spread` rotates destination nodes across lanes. `concentrate` puts all
destination pods on the first node. Same-node clients share their destination's
node; cross-node clients use the next supplied node. Cross-node concentration
stresses one destination node but necessarily also loads the next source node.
Lanes start concurrently, not at an exactly synchronized instant.

## Optional uniform rate diagnostic

`rate-uniform/q1000` is explicitly opt-in through `--profiles`. It uses the same
1000 QPS, 32 connections, target, request size and measurement flags as
`rate/q1000`, adding only Fortio `-uniform` to spread thread scheduling offsets.
The original three-profile default matrix and `rate/q1000` remain unchanged.

```sh
python3 contrib/testing/ztunnel-bench/bench.py \
  --nodes node-a node-b --image fortio/fortio:YOUR_REVIEWED_VERSION \
  --profiles rate-uniform/q1000 --duration 10
```

This profile tests sensitivity to the original rate workload's synchronized
bursts. It is not a production tuning change or a speedup on the original
workload. Results have the distinct `profile: rate-uniform`, `case: q1000` key.
Both arms of a comparison must use the same profile; the paired verifier rejects
uniform versus original rate results. Keep primary results separate, report
actual achieved QPS, and bracket diagnostics with unchanged default runs when
investigating temporal noise. The same live opt-in, enrollment and authenticated
traffic requirements apply.

## Explicit live execution

**Live execution creates pods and sends load. Do not add these flags for an
offline check.** First obtain permission for the selected cluster and workload.
Prerequisites:

* Existing Cilium-managed cluster with ztunnel encryption enabled and healthy
  Cilium agents and `app=ztunnel-cilium` proxies.
* Explicit, ready, untainted, schedulable Linux nodes; at least two for cross-node.
* ztunnel's `istio-proxy` container already configured with `LOG_FORMAT=json`
  and access logging enabled. The harness never changes proxy configuration.
  Plaintext logs, missing authenticated events, or a proxy restart during a trial
  fail the run. A stable proxy with earlier restarts is allowed.
* Correct explicit SPIFFE trust domain, functioning workload certificate
  issuance and namespace enrollment via `io.cilium/mtls-enabled=true`.
* Fortio image available on every chosen node with a `fortio` executable and
  support for the documented flags. Pin the same digest for comparisons.
* kubectl permissions to create/delete benchmark namespaces, pods and
  ServiceAccounts, read nodes and CiliumEndpoints, exec in benchmark pods,
  and read ztunnel pods and logs in `kube-system`.
* Sufficient spare capacity: each lane creates two pods, each requesting
  250m CPU and 128Mi memory, limited to 2 CPU and 256Mi. These fixed limits can
  cap throughput and are part of the experiment, not production sizing.

Only after explicit authorization. This alternate single-profile example is
not the paired AKS matrix:

```sh
python3 contrib/testing/ztunnel-bench/bench.py \
  --execute --allow-live --context YOUR_APPROVED_CONTEXT \
  --nodes YOUR_NODE_A YOUR_NODE_B --image fortio/fortio@sha256:YOUR_REVIEWED_DIGEST \
  --profiles latency/c1-50qps --duration 10 --repetitions 1 \
  --trust-domain spiffe.cilium --output /tmp/ztbench-new-run
```

## Paired AKS comparison

Provision two separately owned, disposable AKS test clusters outside this
runner. Install the exact unmodified upstream revision on one, and the exact HA
revision with two independent SPIRE servers and both reconcilers on the other.
Verify the upstream's actual CA, not just configured flags or running SPIRE
pods. Use native single-server SPIRE only when that revision supports it;
otherwise use its genuine built-in Cilium CA, never a fake CA or sidecars.
Do not patch upstream to resemble HA. Match node count/SKU, region, AKS patch,
OS, storage, stock ztunnel image and Fortio image digest. Match trust domain
where possible, otherwise validate each actual principal with its correct
`--trust-domain` and disclose the difference alongside CA provenance.
The runner installs
no ztunnel proxies or sidecars. It rejects extra labeled ztunnel pods, requires
native `ztunnel-cilium` DaemonSet ownership, and checks proxy UID/restart stability
at setup and every five seconds while waiting for load completion.

Use isolated non-default kubeconfigs. Create one new shared local sync directory
for the pair, accessible to both runner processes. Run these commands
concurrently, once per layout (`spread`, then `concentrate`), with matching
arguments and role-specific nodes/context/output. The workload gate compares
the load matrix, not the intentionally different CA implementations:

The live comparison used 10-second trials, one repetition and two lanes for all
three profiles, both topologies, and both direct/mTLS paths in each layout.
Both arms used `cluster.local`, the same pinned Fortio image and read-only native
resource sampling. Repeat the commands below with `--layout concentrate` and
new role-specific output directories after both peers finish `spread`.

```sh
KUBECONFIG=/path/to/upstream-isolated-kubeconfig \
python3 contrib/testing/ztunnel-bench/bench.py \
  --execute --allow-live --context UPSTREAM_CONTEXT \
  --nodes UPSTREAM_NODE_A UPSTREAM_NODE_B --image FORTIO_IMAGE_AT_DIGEST \
  --duration 10 --repetitions 1 --lanes 2 --allow-concurrency --layout spread \
  --trust-domain cluster.local --resource-metrics \
  --sync-dir /path/to/new-pair-sync --sync-role upstream \
  --output /path/to/new-upstream-spread-results

KUBECONFIG=/path/to/ha-isolated-kubeconfig \
python3 contrib/testing/ztunnel-bench/bench.py \
  --execute --allow-live --context HA_CONTEXT \
  --nodes HA_NODE_A HA_NODE_B --image FORTIO_IMAGE_AT_DIGEST \
  --duration 10 --repetitions 1 --lanes 2 --allow-concurrency --layout spread \
  --trust-domain cluster.local --resource-metrics \
  --sync-dir /path/to/new-pair-sync --sync-role ha \
  --output /path/to/new-ha-spread-results
```

After both peers complete authenticated warmup for a trial, the local shared
gate compares configuration and schedules the measured passes together.
Proxy verification and measured log-boundary collection finish before that
release, so slow preparation cannot consume or miss the shared start window.
Proxy stability remains checked throughout load and during proof collection.
Missing peers time out after five minutes; failed peers and mismatched matrices
fail explicitly. Never reuse a sync directory for a retry. Each result records
the common scheduled UTC timestamp and per-lane invocation start/end bounds;
retain raw Fortio actual timestamps/durations to verify real measured overlap.
Setup and HTTP/API delays are not counted as proof of overlapped load.

Read native ztunnel CPU/working-set metrics only if already available on both
clusters. Record their timestamps and sampling windows separately; do not add
metrics agents or change cluster settings to obtain them. Missing resource
metrics do not invalidate authenticated traffic measurements. Opt in with
`--resource-metrics` on both peers. It reads the existing metrics.k8s.io API,
filters to native proxies, and retains `resource-samples.json` per trial.
Unavailable metrics are explicitly recorded with a reason, not treated as zero.
Samples retain Kubernetes CPU/memory quantities, metric timestamp and averaging
window plus collection UTC. The metrics-server averaging window can overlap
setup or adjacent trials; these samples are not instantaneous CPU measurements.

Duration is bounded to 1..60 seconds, repetitions to 1..5, nodes and lanes to
1..16. More than one lane requires `--allow-concurrency`. Peak offered load is
the profile's QPS multiplied by lanes, up to 16000 QPS for the rate profile.
Only one path/profile/topology trial is active at a time. The output directory
must be new. Creation uses unique `ztbench-*` namespaces and no shared fixtures.
Cleanup deletes only namespaces created by this run after checking their UID
and run label; no existing namespace is labeled or modified. Abrupt process
termination can leave namespaces behind. Review saved manifests and the
`run_id` in results before manually cleaning those exact namespaces.

## Evidence and results

The harness waits for CiliumEndpoint identities and pod addresses before any
requests. A separate one-request warmup then must produce authenticated evidence
for each mTLS pair before measured load starts. Missing enrollment fails before
measurement, rather than timing plaintext and calling it mTLS. Warmup output
and proof are retained separately; warmup proof cannot satisfy the measured
window. Direct traffic uses the same warmup request.

Each mTLS lane requires fresh successful completed **inbound and outbound**
HBONE access events on its measured nodes. Events must match the client IP,
destination pod IP and application port, both workload SPIFFE identities, and
positive sent/received byte counts. Collection requests kubectl runtime
timestamps and locally filters using a separate timestamped native log
boundary from each tested proxy before
warmup and again before measured load. Coordinator timestamps are not compared
to proxy timestamps: node clocks can lag the coordinator enough to make a
successful first warmup completion appear older than its invocation.
Whole-second server-side filtering is refined locally using the exclusive
proxy-specific boundaries. Missing or malformed boundaries fail closed,
without falling back to the coordinator clock. Fractional nanoseconds beyond
Python's microsecond precision are truncated conservatively.
Exact warmup events, including their runtime
timestamps, are also excluded from measured proof. Fresh events on reused
pooled HBONE connections remain valid. Keep clocks synchronized for interpreting
absolute timestamps. Fresh pods and dedicated destinations isolate the evidence from earlier
trials and other lanes. The last matching positive completion per direction per
lane is retained, with compact counts of distinct completed connections.
Churn requires more authenticated completions in both directions than the raw
Fortio `WarmupCalls`: startup requests alone cannot prove measured traffic.
Pooled profiles require positive completions, not one connection per request.
All matching events are still checked for transport errors and identity
mismatches. Unrelated proxy logs and the full churn stream are not retained.
Missing evidence fails
closed, including same-node runs on versions that
do not expose the required authenticated events. HTTP success alone never
establishes mTLS. This evidence uses the proxy's authenticated peer telemetry;
it is not an independent packet capture or cryptographic audit.

`results.json` has a `records` array with `path`, `profile`, `case`,
`rep`, and `metrics` (`qps`, `p50_ms`, `p99_ms`, `errors`, `error_pct`), plus lane,
layout, topology, pod UID/IP/node, command, raw output path and authenticated
events. Profile and case are split, for example `latency` and `c1-50qps`;
`topology` independently records `same-node` or `cross-node`.
Latency values convert Fortio seconds to milliseconds. Metrics are per lane;
percentiles are not averaged across lanes. `gbps` and TCP/iperf3 stream scaling
are not implemented in this first slice. Raw Fortio outputs and generated
manifests are retained in trial subdirectories, with records when available.
Any request errors fail the run after saving that trial's records. Partial
runs retain a top-level `status: failed` and error instead of success-shaped
results. Results with failed status are not a complete comparison.

Failed evidence collection retains bounded `warmup-failure.json` or
`measured-failure.json` with the exact pairs, proxy-specific boundaries and
matched namespace events. It does not retry traffic silently or accept HTTP
success as evidence. `workloads.json` also records the pre-warmup expectations.

Verify both completed layouts against raw per-client results:

```sh
python3 contrib/testing/ztunnel-bench/verify.py \
  --reference /path/to/reference --candidate /path/to/candidate \
  --output /path/to/new-verification.json
```

Verification checks the measured matrix, raw metrics, fresh authenticated
evidence against each proxy's own boundary, and exact warmup exclusion.
For each client, a measured interval of duration `D` inside coordinator
invocation bounds `[invoked, returned]` necessarily contains
`[returned-D, invoked+D]`. All clients on both arms must share a positive
intersection of those conservative intervals. This proves actual parallel
load without assuming that different node clocks agree. Long invocation
delays can prevent this proof even when native timestamps suggest overlap.

A single 10-second comparison is descriptive, not a code-specific diagnosis.
Record actual issuers, revisions, images, resources and node environments.
Repeat unmodified controls and reverse candidate/reference assignments on the
same physical nodes before attributing a tail change to code or configuration.
Different CA providers and unpaired host noise must not be presented as a
demonstrated HA regression. Do not average client p99 values into a combined
p99 or tune request pacing to improve comparison scores.

Offline tests cover parsing, workload-correlated evidence, isolation, execution
gates, and mocked trial lifecycle. An authorized paired AKS run exercised the
10-second, one-repetition, two-lane matrix described above, including independent
authenticated evidence and overlapping measured windows. Other environments,
images, and subsequent changes still require authorized live-cluster testing.
Before submitting to Cilium, human-review all changes and perform the required
live-cluster testing. Provide an honest, accurate
[AI Influence Level](https://danielmiessler.com/blog/ai-influence-level-ail);
the highest level applies to the entire patch. Follow the
[contributing guide](https://docs.cilium.io/en/latest/contributing/development/contributing_guide).
