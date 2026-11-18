.. only:: not (epub or latex or html)

    WARNING: You are looking at unreleased Cilium documentation.
    Please use the official rendered version released here:
    https://docs.cilium.io

.. _encryption_ztunnel:

*************************************
Ztunnel Transparent Encryption (Beta)
*************************************

.. include:: /beta.rst

This guide explains how to configure Cilium to use ztunnel for transparent
encryption and mutual TLS (mTLS) authentication between Cilium-managed endpoints.
ztunnel is a purpose-built per-node proxy that provides transparent Layer 4 mTLS
encryption and authentication for pod-to-pod communication.

When ztunnel is enabled in Cilium, the agent running on each cluster node
establishes a control plane connection with the local ztunnel proxy. Cilium
enrolls pods into the mesh on a per-namespace basis, allowing fine-grained
control over which workloads participate in mTLS encryption. Enrolled pods have
their traffic transparently redirected to the ztunnel proxy using iptables rules
configured in their network namespace, where the traffic is encrypted and
authenticated using mutual TLS before being sent to the destination.


Generating secrets for authentication
=====================================

.. warning::

   By default (``encryption.ztunnel.ca.type=internal``), Cilium uses a
   built-in CA to issue workload certificates. The built-in CA is intended
   for testing and evaluation only. Do not use it in production.

Cilium's ztunnel integration requires a set of private keys and accompanying
to certificates be present via Kubernetes secrets. This follows the same pattern
as IPsec key injections.

These keys can be generated with the following bash script prior to deploying
Cilium.

.. literalinclude:: ../../../examples/kubernetes-ztunnel/generate-secrets.sh
   :language: bash

The 'bootstrap' keys are used to secure the connection between ztunnel and
Cilium's xDS and certificate server implementation.

The 'ca' keys are used as the root certificate for creating in-memory and
ephemeral client certificates on ztunnel's request.

Enable ztunnel in Cilium
========================

Before you install Cilium with ztunnel enabled, ensure that:

* The necessary Kubernetes secrets are available.
* Cluster Mesh is not enabled (ztunnel is currently not compatible with Cluster Mesh).

.. tabs::

    .. group-tab:: Cilium CLI

       If you are deploying Cilium with the Cilium CLI, pass the following
       options:

       .. parsed-literal::

          cilium install --version |CHART_VERSION| \\
             --set encryption.enabled=true \\
             --set encryption.type=ztunnel

    .. group-tab:: Helm

       If you are deploying Cilium with Helm by following
       :ref:`k8s_install_helm`, pass the following options:

       .. parsed-literal::

           helm install cilium |CHART_RELEASE| \\
             --namespace kube-system \\
             --set encryption.enabled=true \\
             --set encryption.type=ztunnel


.. _ztunnel_spire_installation:

Chart-managed SPIRE
===================

Set ``encryption.ztunnel.ca.type=spire`` to use SPIRE for workload
certificates. The chart installs SPIRE when
``encryption.ztunnel.spire.install.enabled=true``. The default installation
still uses one server, a persistent SQLite datastore, the disk KeyManager, and
the existing bootstrap sidecar. The operator uses the SPIRE Entry API unless
``encryption.ztunnel.spire.ha.enabled=true``.

For a new bundled installation, the main feature controls are
``encryption.ztunnel.spire.ha.enabled=true`` and
``encryption.ztunnel.spire.ha.replicas``. CRD installation,
controllers, bootstrap registration, and the shared-root reference are derived
from those settings. The existing SPIRE/ztunnel enablement and the platform
prerequisites below still apply.

With CRD registration, the operator writes one literal ``ClusterStaticEntry``
per ServiceAccount in enrolled namespaces, including unused ServiceAccounts.
Each workload entry has exactly the namespace and ServiceAccount selectors;
registration does not enumerate Pods. Each server runs a colocated
``spire-controller-manager`` that reconciles those resources into its own
server over a pod-local private API socket. SCM does not use leader election,
a shared SQLite database, or a publisher component. The Cilium operator does
use its existing elected-leader lifecycle: it establishes the required CRD,
then verifies or creates exactly two bootstrap ``ClusterStaticEntry`` resources
before enabling workload registration. These are the SPIRE agent node alias
and ztunnel, not the optional Cilium-agent and operator identities.

HA is opt-in, defaults to disabled, and requires the chart-managed SPIRE
installation (``encryption.ztunnel.spire.install.enabled=true``). Do not
enable it for other consumers
that still need the optional identities without providing those registrations
separately. There are two bootstrap entries plus one entry per enrolled
namespace/ServiceAccount pair, not one shared workload identity. Existing
socket mounts and shared authorization settings are retained. The non-HA
Entry API backend and its bootstrap sidecar are unchanged.

HA derives the workload parent from the SPIRE agent alias,
``spiffe://<trust-domain>/ns/<install.namespace>/sa/<install.agent.serviceAccount.name>``.
The ztunnel identity itself is also parented to that alias. The non-HA backend
keeps the ``/ztunnel`` workload parent.

Owned workload and bootstrap entries are classless, and the chart-managed
controller watches classless entries. With ``encryption.ztunnel.spire.ha.enabled=true``,
Helm sets the operator flag ``--mesh-auth-spire-ha-enabled`` and mounts the
``cilium-operator-spire-bootstrap`` ConfigMap read-only at
``/etc/cilium/spire-bootstrap`` on the operator. It contains the pinned CRD
(``clusterstaticentries.yaml``) and two entry definitions (``agent.yaml`` and
``ztunnel.yaml``) rendered with the release's trust domain, cluster, namespaces
and ServiceAccounts. Helm does not apply these files as Kubernetes resources.
The operator validates all three before making any changes. Missing or invalid
files fail startup rather than selecting a different registration backend.

With HA disabled (the default), the chart omits the flag, ConfigMap and mount.
An unset or false operator flag retains the direct Entry API backend for SPIRE
ztunnel without reading any bootstrap files. Use the Helm value rather than
setting the flag in ``operator.extraArgs``.

The controller reconciles only ``ClusterStaticEntry`` resources. It does not
require the ``ClusterSPIFFEID`` or ``ClusterFederatedTrustDomain`` CRDs. Admission
webhooks are disabled with ``ENABLE_WEBHOOKS=false``; no webhook resources or
webhook RBAC are installed. Kubernetes still enforces the CRD's OpenAPI
schema. Controller logs and resource status report semantic registration
failures that the schema cannot detect.

The chart wires ztunnel to the local SPIRE delegated identity socket and the
containerd CRI socket. Override
``encryption.ztunnel.spire.containerRuntimeSocketPath`` if containerd uses a
different path. A read-only socket mount still grants privileged access to the
runtime API; it is not a read-only API authorization boundary. The configured
SPIRE trust domain is used consistently in registration, xDS workload
identities, and ztunnel's SPIRE bundle lookup.

Single-server CRD registration
------------------------------

CRD registration does not require redundancy. Enable
``encryption.ztunnel.spire.ha.enabled=true``, set
``encryption.ztunnel.spire.ha.replicas=1``, and keep
``server.dataStorage.enabled=true`` for a persistent single server. The bundled
CRD is installed by the elected operator if missing. A persistent single server
keeps its own CA and does not require a new upstream root Secret unless
``server.ca.upstreamSecret`` is explicitly set. For an existing release, follow
the trust migration requirements below.

Multiple SPIRE servers
----------------------

``encryption.ztunnel.spire.ha.replicas`` controls the number of
SPIRE server/controller pairs, not database replicas. When HA is enabled,
omitting it selects two pairs. Explicit values must be integers from 1 through
2147483647; strings, booleans, fractions, null and out-of-range values are
rejected. When HA is disabled, any explicit ``ha.replicas`` value is an error,
even if SPIRE installation itself is disabled. The default values intentionally
omit this key. Non-HA installation remains a single server.

Each server gets its own
PVC by default. SQLite data is not replicated between servers; their controllers
reconcile the same CRD registration intent into independent stores.

More than one server requires CRD registration and an existing shared root CA
Secret. The root reference automatically selects
``spire-upstream-ca`` in the SPIRE namespace. Override
``encryption.ztunnel.spire.install.server.ca.upstreamSecret`` only when a
different existing Secret is required. The chart rejects unsupported
combinations rather than creating unrelated trust roots.

Before installing, provision the following outside this chart:

* The existing ``cilium-ztunnel-secrets`` Secret in the Cilium namespace, as
  described above. The current Cilium xDS server still needs its bootstrap and
  built-in CA key/certificate files even when ztunnel requests workload
  certificates from SPIRE.
* An existing SPIRE namespace and its ``spire-upstream-ca`` Secret containing
  ``tls.crt`` (one PEM-encoded self-signed root CA certificate) and ``tls.key``
  (its matching private key).
  The certificate must permit CA signing and at least one intermediate CA.
  Its validity must cover the SPIRE issuing CA lifetime. Back up and manage
  this root using your platform's CA lifecycle procedures.
* A suitable default StorageClass, or an explicit
  ``server.dataStorage.storageClass``, that can provision one ReadWriteOnce PVC
  per replica. Each claim requests 1 GiB by default. Account for disk topology
  and attachment constraints when selecting storage and node placement.
* At least as many schedulable Linux nodes as server replicas. Unless
  ``server.affinity`` is explicitly supplied, multiple servers require
  different nodes using ``kubernetes.io/hostname`` anti-affinity. Overriding
  placement can remove protection against node failure.

The following values describe a new release using an existing
``cilium-spire`` namespace. They need no storage-mode or root-name override:

.. literalinclude:: ../../../examples/kubernetes-ztunnel/spire-ha.yaml
   :language: yaml

For a source checkout, render the complete installation without contacting a
cluster using:

.. code-block:: shell-session

    helm template cilium ./install/kubernetes/cilium --namespace kube-system \
      --values ./examples/kubernetes-ztunnel/spire-ha.yaml

The StatefulSet creates claims such as ``spire-data-spire-server-0`` and
``spire-data-spire-server-1``. Each stores that server's SQLite database and disk
KeyManager state. No SQLite file is shared. Scaling from two to three servers
adds a new claim without changing existing claim templates or deleting data.

Each server uses the disk UpstreamAuthority to obtain its own issuing CA from
the same root. The controller does not mount the root key. The private API
socket remains pod-local ``emptyDir`` storage, independent of database
persistence. SPIRE server pods default to UID/GID and ``fsGroup`` 1000, matching
the SPIRE image user, with or without ``ha.enabled``;
``server.podSecurityContext`` overrides these defaults.
``server.securityContext`` applies to the server and its ``cilium-init`` or
controller-manager sidecar so their socket permissions remain compatible. Keep
a suitable ``fsGroup`` when changing UIDs so the Secret and data volumes remain
accessible.

The Service selects all ready server pods and uses ``ClientIP`` affinity to
keep each agent on one datastore. Attested-node state is not replicated.
Agents must re-attest when they move to another server. This topology is for
X.509-SVIDs; it does not provide JWT-SVID key replication or guarantee
uninterrupted certificate requests during failover.

The Service type defaults to ``ClusterIP``. With more than one server, the
chart also accepts ``NodePort`` and ``LoadBalancer`` and rejects other types,
such as ``ExternalName``. ``NodePort`` and ``LoadBalancer`` Services keep the
cluster IP, server selector and ``ClientIP`` affinity that bundled agents use
through the internal ``spire-server`` Service name. Access through a node port
or load balancer is outside this topology; validate that path and its failover
behavior separately.

For advanced disposable storage, explicitly set
``server.dataStorage.enabled=false``. CRD mode then uses ``emptyDir`` SQLite
storage and an in-memory KeyManager. The conventional shared root is selected
even with one replica, so local-store loss does not replace the trust root.
This is not the default and is not selected when the replica count changes.

CRD ownership and upgrades
--------------------------

The chart pins the upstream controller-manager v0.8.1 image by digest and
explicitly enables only ``ClusterStaticEntry`` reconciliation.
``ClusterSPIFFEID`` and federation reconciliation remain disabled.

The chart packages the reviewed v0.6.2 ``ClusterStaticEntry`` schema, which
supports the fields consumed by controller-manager v0.8.1. The latter's CRD
adds only top-level ``required: [metadata, spec]`` and updates generator
metadata; it does not change field schemas, the served/storage version or
conversion. Operator-produced objects always contain both required fields.

HA startup creates the mounted schema if missing, waits for its
``Established`` condition, and rejects name conflicts, deletion and schema
differences. An existing matching schema is read without adopting or updating
it. Schema upgrades require a separate compatibility review. Other SPIRE
controller-manager CRDs are not required and are not installed or deleted.
SPIRE server and agent images remain pinned to 1.15.3.

This SPIRE-specific startup is independent of ``--skip-crd-creation``. That
flag still protects the general Cilium CRD installer, including deployments
whose live Cilium schemas are newer than the operator source. Enabling HA does
not turn general Cilium CRD creation back on.

The chart does not install CRDs or bootstrap CSEs. A missing CSE CRD is
handled on either installation or upgrade. The chart configures the
cluster-scoped names ``spire-bootstrap-agent`` and ``spire-bootstrap-ztunnel``
for the SPIRE agent node alias and ztunnel bootstrap entries. The leader
checks both bootstrap objects before creating missing ones. Existing objects
must have the exact expected specs and
``app.kubernetes.io/managed-by=cilium-operator-spire-bootstrap``, with no
owner references. Matching objects are not updated;
UIDs, status, finalizers and unrelated metadata survive repeated leader
startups. Conflicts and RBAC failures fail startup explicitly. Known transient
API failures and creation races are retried within bounded startup waits.
Readiness here means persisted bootstrap intent, not convergence in every
SPIRE store.

Operator-created ServiceAccount resources are owned by
``cilium-operator-ztunnel`` and are not Helm-managed. The controller watches
classless resources and manages only SPIRE entry IDs prefixed with
``cilium.``. Set
``encryption.ztunnel.spire.install.server.controllerManager.entryIDPrefix``
only to the intended ownership prefix and preserve it across upgrades.
The chart never enables ``entryIDPrefixCleanup``.
On connected upgrades of chart-managed SCM, changes to its existing prefix are
rejected until a separate registration migration establishes the new scope.
Offline rendering cannot establish that migration, so preserve the prefix
explicitly.
It does not adopt or garbage-collect existing direct-API registrations.
Avoid sharing these classless resources between unrelated trust domains.

Each v0.8.1 controller performs an initial reconciliation and periodic
reconciliation after its default ten-second idle interval, in addition to
watch-triggered work. Leader election is disabled so every server's
local store is reconciled. Shared CSE status is informational, not a
per-server acknowledgement: it does not prevent another controller from
repairing its own missing or stale registration. Successful API reads are
required before collection; an unavailable CSE or SPIRE entry listing must
not be treated as an empty desired state.

When RBAC or ServiceAccounts are managed externally, supply the equivalent
permissions and accounts yourself. The server needs PSAT token reviews and
pod/node reads, bundle ConfigMap access, and CRD get/list/watch plus status
updates. The operator needs its existing ClusterStaticEntry producer
permissions and CRD get/create permission. The operator's existing general CRD
RBAC already supplies get/create; HA does not add schema update or delete
permission. No component needs Kubernetes API permission to read the root
Secret; Kubernetes mounts it into the server.

Migration and verification
--------------------------

Treat migration from the legacy installation as a planned maintenance
operation, not a replica-count-only upgrade:

* Preserve and back up the existing trust root and registration intent before
  changing producers, storage, or upstream CA settings. Moving to an unrelated
  root requires a coordinated trust migration and certificate refresh.
* Before scaling a persistent single server to multiple servers, prepare the
  shared root and explicitly set ``server.ca.upstreamSecret`` after planning
  the trust migration. When scaling back to one persistent server, retain the
  existing shared root name with that same override.
  On a connected upgrade, the chart checks the existing StatefulSet's
  root reference and rejects an automatic root transition. It never reads
  Secret contents. Offline rendering cannot verify the previous root.
* Back up the entire legacy server volume consistently and test restore
  before enabling HA. The upgrade discards **all** registrations, attested
  node records, bundle/CA records, and any other state in its SQLite database.
  Export registration intent that must survive and express it as CSEs;
  SCM does not adopt old unprefixed entries. Inventory any other direct-API
  producers and stop them from recreating entries during migration.
* Use a connected Helm upgrade with hooks enabled. Helm verifies the previous
  release, server configuration, and running non-HA writer on the bound
  ``ReadWriteOnce`` server-0 claim. A pre-upgrade pod on the writer's node
  records the legacy database inode on that volume without changing SQLite.
  The replacement server's first init container consumes that authorization
  after Kubernetes terminates the old pod and before SPIRE or SCM starts.
  Only ``datastore.sqlite3`` and its ``-wal``, ``-shm``, and ``-journal``
  files are removed. A completion receipt on the claim prevents erasing the
  new database on restart or replay. Do not remove these receipts.
* The reset leaves ``keys.json``, other files, PVCs, other ordinals, and the
  upstream CA Secret in place. Even a single persistent server needs the
  intended existing upstream root for this transition: keeping keys alone
  does not preserve the old trust bundle. Existing HA stores, fresh installs
  and disposable storage do not get a reset. Offline templates cannot detect
  this transition and are not a migration procedure.
* Keep exclusive control of the claim and let the StatefulSet shut down
  server-0 normally. Do not force-delete pods, replace claims, restore data,
  or allow other writers during the rollout. If the hook cannot share the
  existing claim on the same node, the previous workload cannot be verified,
  or storage uses a different access mode, plan an offline migration instead.
  The Helm identity needs permission to inspect the StatefulSet, ConfigMaps
  and PVC, list namespace pods, and run hook pods. No new runtime RBAC is
  granted to SPIRE.
* Neither automatic rollback nor ``helm rollback`` restores erased data.
  Recover the matching volume backup and trust configuration with writers
  stopped. After returning to non-HA, use a **new upgrade** to enable HA
  again, not a rollback to a historical HA revision. A rollback to a reset
  revision whose receipt is missing is refused by its pre-rollback hook.
* The PVC default applies at every replica count. Changing
  ``volumeClaimTemplates`` is not supported by an in-place StatefulSet update.
  Moving between PVC and disposable storage requires explicit StatefulSet
  recreation with the intended values. The chart does not destroy old PVCs
  or convert their contents. Retain explicit storage settings when upgrading
  an installation that intentionally uses disposable storage.
* Use ``install.existingNamespace=true`` for a namespace already managed
  outside this release. A chart-managed SPIRE namespace with an upstream root
  reference is annotated for retention so uninstall does not delete that root
  indirectly. Do not change namespace ownership during the same migration.
* The chart neither generates nor reads the root Secret during rendering and
  does not automate root rotation. Root changes require explicit lifecycle
  planning; do not treat replacing Secret contents as a safe rotation procedure.
* Before relying on HA's two bootstrap identities, establish that the Cilium
  agent and Cilium operator identities registered by the single-server
  installation have no other consumers, and prove fresh SPIRE-agent node
  attestation, fresh delegated issuance, renewal and cross-node mTLS.

Before relying on redundancy, verify registration entries on **each** server,
agent attestation, and cross-node mTLS in an isolated test environment. Pod
readiness and the controller's shared resource status do not prove that every
replica has converged. In particular, controller v0.8.1's readiness endpoint
checks controller health, not successful reconciliation of every entry.
Exercise pod loss, node loss, local-store loss, and certificate renewal with
your cluster's routing and storage behavior. Helm rendering alone cannot prove
runtime failover.

External SPIRE
--------------

With ``encryption.ztunnel.spire.install.enabled=false``, the chart does not
install servers, agents or controllers, and the operator uses the SPIRE Entry
API backend. ``encryption.ztunnel.spire.ha.enabled=true`` is rejected in
this mode: HA registration relies on the chart-managed SPIRE servers and their
controller-manager sidecars.

The external installation must provide PSAT and bootstrap registration,
delegated identity authorization, shared trust and appropriate routing.
Existing ``encryption.ztunnel.extraEnv``, ``extraVolumes``
and ``extraVolumeMounts`` wiring is retained. When moving to chart-managed
SPIRE, remove manually supplied ``SPIRE_ENABLED``,
``SPIRE_ADMIN_ENDPOINT_SOCKET``, ``CONTAINER_RUNTIME_SOCK_PATH``,
``TRUST_DOMAIN`` and ``CLUSTER_DOMAIN`` variables and the reserved
``spire-agent-socket`` and ``container-runtime`` volumes. The chart supplies
these from its SPIRE values and rejects duplicates.

Enrolling Namespaces
====================

After enabling ztunnel in Cilium, you need to explicitly enroll namespaces to
enable mTLS encryption for their workloads. This is done by applying a label
to the namespace:

.. code-block:: shell-session

    kubectl label namespace <namespace-name> io.cilium/mtls-enabled=true

To verify that a namespace is enrolled:

.. code-block:: shell-session

    kubectl get namespace <namespace-name> --show-labels

When a namespace is enrolled:

* All existing pods in the namespace (except ztunnel pods themselves) are enrolled
* Iptables rules are configured in each pod's network namespace for traffic redirection
* Pod metadata is sent to the ztunnel proxy via the ZDS protocol
* Future pods created in the namespace are automatically enrolled

To disenroll a namespace:

.. code-block:: shell-session

    kubectl label namespace <namespace-name> io.cilium/mtls-enabled-

This will:

#. Disenroll all pods in the namespace from ztunnel
#. Remove the iptables rules from each pod's network namespace
#. Notify ztunnel to stop processing traffic for those workloads

When ``encryption.ztunnel.spire.ha.enabled=true``, each managed ``ClusterStaticEntry``
has a ``spire.cilium.io/namespace`` label for namespace-scoped queries. Its
``spire.cilium.io/service-account`` annotation still holds the full
``namespace/serviceaccount`` identity. Only
``app.kubernetes.io/managed-by=cilium-operator-ztunnel`` establishes ownership;
the namespace label does not authorize adoption or deletion.

Reconciliation backfills or corrects namespace labels on existing owned entries.
The global orphan sweep, run every 10 seconds, also repairs labels on retained
entries and removes stale entries regardless of their namespace label. Cleanup
of unlabeled or mislabeled entries may wait for a successful global sweep;
normal namespace pruning does not fall back to scanning every owned entry.
Malformed identity annotations produce errors rather than permitting deletion.
Label recovery does not rename resources or change their SPIRE specifications.

Validate the Setup
==================

#. Check that ztunnel has been enabled:

   .. code-block:: shell-session

      kubectl -n kube-system describe cm cilium-config | grep enable-ztunnel -A2

   You should see output indicating that ztunnel encryption is enabled.

#. Check which namespaces are enrolled:

   .. code-block:: shell-session

      kubectl get namespaces -l io.cilium/mtls-enabled=true

   This shows all namespaces labeled for ztunnel enrollment.

   To verify that these namespaces are actually enrolled in the StateDB table:

   .. code-block:: shell-session

      kubectl exec -n kube-system ds/cilium -- cilium-dbg statedb dump | jq '.["mtls-enrolled-namespaces"]'

   The results of this query should show which namespaces have been successfully
   processed by the enrollment reconciler.

#. Run a ``bash`` shell in one of the Cilium pods hosting a mtls-enrolled pod with
   ``kubectl -n kube-system exec -ti pod/<cilium-pod-hosting-mtls-pod> -- bash``
   and execute the following commands:

   Install tcpdump

   .. code-block:: shell-session

       $ apt-get update
       $ apt-get -y install tcpdump

   Check that traffic is encrypted. In the example below, this can be verified
   by the fact that packets will have a destination port of 15008 (HBONE).
   In the example below, ``eth0`` is the interface used for pod-to-pod
   communication. Replace this interface with e.g. ``cilium_vxlan`` if
   tunneling is enabled.

   .. code-block:: shell-session

       tcpdump -i eth0 port 15008
       tcpdump: verbose output suppressed, use -v or -vv for full protocol decode
       listening on eth0, link-type EN10MB (Ethernet), snapshot length 262144 bytes
       13:00:06.982499 IP 10.244.1.95.15008 > 10.244.2.3.33446: ...
       13:00:06.982536 IP 10.244.2.3.33446 > 10.244.1.95.15008: ...
       13:00:06.982675 IP 10.244.2.3.33446 > 10.244.1.95.15008: ...


Which traffic is encrypted
==========================

The following table denotes which traffic is encrypted with ztunnel depending
on whether the communicating endpoints are enrolled and where they are located.
Traffic is only encrypted when both the source and the destination are enrolled
in ztunnel.

Unlike :ref:`encryption_wg` and :ref:`encryption_ipsec`, which only encrypt
traffic leaving a node, ztunnel also encrypts traffic between enrolled pods on
the same node.

+------------------+-------------------------+-----------+
| Origin           | Destination             | Encrypted |
+==================+=========================+===========+
| Enrolled Pod     | local or remote         | Yes       |
|                  | Enrolled Pod            |           |
+------------------+-------------------------+-----------+
| Enrolled Pod     | local or remote         | No        |
|                  | Non-enrolled Pod        |           |
+------------------+-------------------------+-----------+
| Non-enrolled Pod | local or remote         | No        |
|                  | Enrolled Pod            |           |
+------------------+-------------------------+-----------+
| Enrolled Pod     | local or remote Node    | No        |
+------------------+-------------------------+-----------+
| Node             | local or remote         | No        |
|                  | Enrolled Pod            |           |
+------------------+-------------------------+-----------+

* **Enrolled Pod**: Cilium-managed K8s Pod running in a namespace enrolled in
  ztunnel.
* **Non-enrolled Pod**: Cilium-managed K8s Pod running in a namespace that is
  not enrolled in ztunnel.
* **Node**: K8s host running Cilium, or Pod running in the host network
  namespace. Nodes cannot be enrolled in ztunnel.
* **local** / **remote**: The destination runs on the same node as the origin
  or on a different node, respectively.

Limitations
===========

* The ztunnel integration currently only supports enrollment via namespace
  labels. Pod-level enrollment is not supported.

* Only TCP traffic is currently supported for mTLS encryption. UDP and other
  protocols are not redirected to ztunnel.

* The integration requires iptables support in the kernel and cannot be used
  with environments that do not support iptables (such as some minimal container
  runtimes).

* Ztunnel interferes with Cilium network policy as traffic is encrypted before
  it leaves the pod, meaning L4 policies won't work except for directly
  targeting the ztunnel HBONE port (15008).

Known Issues
============

* The built-in CA (``encryption.ztunnel.ca.type=internal``) is for testing
  only and is not suitable for production. See
  `Generating secrets for authentication`_. Integration with SPIRE
  (``encryption.ztunnel.ca.type=spire``) is in progress and will be the
  recommended CA for production use.

* Cluster Mesh is not currently supported when ztunnel is enabled. Attempting
  to enable both will result in a validation error.

* Pods without a network namespace path (such as host-networked pods) cannot
  be enrolled in ztunnel and will be skipped during enrollment.
