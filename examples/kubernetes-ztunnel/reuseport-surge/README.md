<!-- This file was not reviewed by a human before submission -->
# Staged ztunnel replacement with SO_REUSEPORT

This two-node demo upgrades the published Cilium agent binaries from 1.20.4 to
1.20.5, then actually replaces both ztunnel processes. Both charts pin the
same ztunnel v1.0.0 image. It demonstrates process replacement, not a proxy
binary version change or migration of an existing TCP socket.

The chart changes are opt-in via the annotation in `values.yaml`. Without it,
the original readiness endpoint, command, ZDS socket and chart label are
unchanged. The driver uses checksum-pinned published chart packages with just
this branch's ztunnel DaemonSet template substituted. No postrenderer, custom
proxy image or registry is required.

## Run

**Use a disposable cluster, not a production or shared cluster.** The fixture
requires two Linux amd64 workers, BYO CNI (no existing CNI), kube-proxy, an
IPv4 pod CIDR, and permissions to install Cilium cluster-wide. Use a Linux
amd64 shell with Helm 4, kubectl, bash, OpenSSL, a C compiler with static libc,
and Python 3.10+ with PyYAML. Keep the two node clocks synchronized.

From `examples/kubernetes-ztunnel/reuseport-surge`:

```bash
export SURGE_STATE="$(mktemp -d)"
bash demo.sh render       # downloads pinned charts; no cluster access
```

In the same shell, select a dedicated kubeconfig file and its current context.
Confirm the `kube-system` namespace UID against the cluster you intend to use.
`setup` refuses existing Cilium or fixture resources; the other commands check
the identity recorded in the private state directory.

```bash
export KUBECONFIG=/absolute/path/to/your/dedicated/config
export SURGE_CONTEXT='<confirmed context>'
kubectl --context "$SURGE_CONTEXT" get ns kube-system -o jsonpath='{.metadata.uid}{"\n"}'
export SURGE_CLUSTER_UID='<confirmed namespace UID>'
export SURGE_POD_CIDR='<your dedicated cluster pod CIDR>'
bash demo.sh setup && bash demo.sh run
```

`run` verifies application receipts and HBONE records in both directions. From
a healthy .4 or .5 deployment, run `bash demo.sh deadline` to deliberately keep one
connection alive past its old proxy's drain deadline (60 seconds by default). Expect that
socket to disconnect without a reconnect; the control stream closes normally
and fresh traffic continues. `bash demo.sh reset && bash demo.sh run` replays
the version upgrade. Reset is **interruptible maintenance**, not an upgrade
technique. Never run two drivers against the same cluster concurrently.

## How to interpret it

1. Upgrade the agents first, leaving the two old proxies serving. Restarting
   the agents and rolling the proxies simultaneously can drop ZDS readiness
   and cause Kubernetes to terminate old pods before replacements can serve.
2. Roll the real proxies with `maxSurge: 1`, `maxUnavailable: 0`. The helper
   starts the native binary as PID 1; readiness probes check that this process
   owns the specific loopback health socket. Each replacement holds its private
   enrollment link closed until its local workload and certificate have warmed.
   The test verifies that it owns no listening sockets in the workload network
   namespace during this hold.
3. Admit the new process. Verify distinct old/new socket inodes at the same
   workload listen addresses, then allow the old process to drain. The bounded
   preStop (at most 100 seconds) ends before SIGTERM starts the native drain.
   The pod grace is at least 100 seconds plus the drain plus 10 seconds for exit.
   The test attributes fresh connections during drain to the
   replacement, and existing streams to the old process through voluntary close.

Look in `$SURGE_STATE/runs/<id>` for the per-run verification result, phase
counters, old/new UIDs, socket ownership, and matched application and proxy
records. A fresh application socket is not necessarily a fresh TLS handshake:
HBONE can multiplex streams. This is a fixed-workload demo with explicit gates,
not an autonomous production upgrade controller. After a steady-state pod
recreation `bash demo.sh recover` can re-admit a warmed pod; it refuses to
operate during an overlapping rollout.

Set `--set encryption.ztunnel.drainTimeoutSeconds=35` to change the native
timeout in seconds for the staged demo only. This is a startup setting: it
affects the new pods when they next retire, not a drain already in progress.
To test both settings, start with `setup` without an override. Then run
`SURGE_DRAIN_SECONDS=35 bash demo.sh deadline` twice. The driver passes the
Helm override for the replacements. The first run retires the default (60s)
generation; the second retires the 35s generation. The verifier checks the
old process's admin config, forced-drain log, client EOF, kubelet-reported
container finish time and exit code, remaining pod grace, and fresh traffic.

The driver leaves the installation running. Destroy only your disposable
cluster when finished. Keep the private state directory out of version control.
