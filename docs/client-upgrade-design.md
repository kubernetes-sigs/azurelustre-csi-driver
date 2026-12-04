# Compatible CSI and Lustre client upgrades

This design covers the extension, Helm, and manifest installations. It replaces
the proposed centralized status/activation controller with node-local activation.
The [operator guide](upgrade-csi-driver.md) describes the supported procedures.

## Approach

Use a hybrid policy: preserve a compatible resident client while it is in use;
activate its replacement when the node becomes naturally idle; let the customer
schedule maintenance for urgent adoption. The driver never cordons, drains,
evicts workloads, or force-removes modules.

| Alternative | Benefit | Limitation |
| --- | --- | --- |
| Wait for workload completion or node replacement | Preserves running workloads; new nodes get the target | A continuously mounted node can lag indefinitely |
| Require workloads to stop for every activation | Gives the operator a predictable maintenance opportunity | Makes ordinary compatible updates needlessly disruptive |
| Hybrid (selected) | Automatic adoption when idle, with an explicit urgent-maintenance path | A deadline requires customer action if mounts never disappear |

Zero workload disruption and guaranteed finite adoption cannot both be promised
for an indefinitely mounted module. The extension's container rollout can finish
while kernel adoption remains pending. Never report a kernel fix as applied just
because the containers or on-disk packages were updated.

## Ownership and safety

The existing node driver and loader share a host-backed lock file. CSI kernel
operations hold shared locks; module replacement holds the exclusive lock and
rechecks kernel references and Lustre devices. No observed I/O is not sufficient
evidence of idleness. Unknown usage defers activation.

An incomplete-activation marker survives pod replacement on the same boot.
Fresh mounts stay gated until the target or a supported fallback is verified.
Already-mounted retries and cleanup remain available when userspace installation
or runtime preparation is pending, provided the driver can interpret the existing
mount state. An incompatible mount-state generation requires the original driver
to finish cleanup; it is not bypassed to make startup appear successful.

Node drivers directly arbitrate one named Kubernetes Lease using resource-version
checks. Only one voluntary replacement of a healthy client runs per installation.
A failed or uncertain switch retains its slot; elapsed time is not fencing.
API failure defers voluntary switching, not otherwise supported normal mounts.
Cold startup and AKS node failures are not controlled by this switch budget.

There is no new status-controller deployment, leader election, fleet-status CRD,
or fact-heartbeat service. The existing external provisioner's leader election is
unrelated and remains unchanged. Centralized image-policy admission and the
previous proposed fleet-status API are outside this change, not implemented by
the file lock.

## Version skew and package retention

A release ships a driver/userspace pair and an explicit, qualified set of
resident module builds for each OS, architecture, and kernel. Qualify new
userspace with every supported older module, including skipped releases; do not
infer compatibility from the base Lustre version. Reverse skew for rollback
requires separate qualification.

There is no automatic expiration or forced unload of a supported resident build.
A node can lag while its exact combination remains supported. A release that
cannot support that skew needs explicit migration rather than an automatic
compatible update. Support retirement and urgent advisories must state the
operator action; this implementation does not invent a calendar support SLA.

Removing a package from the repository does not remove a loaded module.
Continued operation still needs compatible userspace. A cold start or rollback
that needs unavailable package bytes is not guaranteed. Before switching, stage
the exact previous kmod when available for best-effort recovery. Missing fallback
artifacts must be reported and must not be presented as a rollback guarantee.

## Urgent fixes

The release/security advisory identifies affected and fixed builds, urgency, and
whether maintenance is necessary. For adoption on a continuously busy node, the
customer prevents new Lustre consumers, safely stops or relocates existing ones,
and waits for unmount cleanup. Cordon alone does not release existing mounts.
Preserve PVCs and data, verify the loaded fixed build, then resume workloads.
An incompatible fix uses an explicit migration even when urgent.

## AKS platform interaction

Compatible releases use DaemonSet RollingUpdate for container delivery; this is
separate from the installation-wide client-switch budget. Pod replacement must
not unload a resident client merely because a container received SIGTERM.
Release trains govern availability, while the extension update policy governs
automatic version selection. Major extension/chart changes require explicit
selection and a supported migration; image tags are not that version boundary.

Node-image upgrades, reimage, and replacement select modules for the actual new
kernel and lose the former kernel's loaded state. They are AKS lifecycle
operations, not in-place client activation, and can affect workloads themselves.
[Kernel Upgrade Resilience](https://dev.azure.com/msazure/One/_workitems/edit/37371294)
owns DKMS autoinstall and weak-module work. Its
[CSI fallback task](https://dev.azure.com/msazure/One/_workitems/edit/37371303)
is a dependency, not an already-delivered capability or an implicit expansion of
this PR. An unavailable target for a new kernel needs actionable diagnostics;
this change does not install a different host kernel to work around it.

## Visibility and rollback

Document fleet inspection of node name, kernel, loaded and desired builds,
activation state, and required action. Obtain these from live node-local state
and logs, without a continuously running central status service. Distinguish
waiting for idle, missing packages, waiting for the Lease, failed activation,
verified fallback, and current state.

An extension or Helm rollback changes containers and desired packages, not
resident modules. A qualified older driver/userspace pair keeps using a compatible
newer module until a safe idle downgrade. An incompatible rollback needs
maintenance first; Helm success does not prove runtime compatibility. Test
rollback after both partial and complete client adoption. Recovery from a failed
individual switch is distinct from rolling back an extension release.

## Install paths and qualification

The extension chart, bare Helm, and install script use the same runtime, state,
Lease, and safety rules. Keep the existing installation owner, CSI driver name,
and namespace; do not apply script manifests over a chart-managed installation.
Legacy or incompatible release crossings need their documented migration.

Conformance must execute upgrades, not merely inspect version metadata:

- Continuous checksum/write I/O during upgrades with and without a module change.
- Fresh mounts on a compatible older resident module, then natural-idle adoption.
- Skipped compatible releases and operator-controlled urgent maintenance.
- Rollback before, during, and after partial or complete adoption.
- Scale-out and supported node-image/kernel changes, with actual identities.
- Missing target/previous packages and interrupted cold startup or activation.
- Concurrent mount/unmount versus switching, API/Lease failure, and holder recovery.
- Each supported OS/architecture and extension, Helm, and manifest installation.

Unit and shell regressions cover deterministic failure paths. Native-kernel and
actual extension-platform qualification are separate release gates; neither mocks
nor historical results from the former controller design satisfy those gates.

### Running the real-I/O upgrade test

The [client upgrade test](../test/long-haul/client-upgrade-test.sh) runs checksum
I/O while the driver rolls out, verifies a fresh consumer on the busy resident
client, waits for natural-idle adoption, then repeats the busy/idle checks during
rollback. Run it once with an unchanged module and once with a changed module
for every supported OS/architecture and installation method.

Use only a separately approved disposable cluster, dedicated idle-capable node,
workload namespace, and already-bound test PVC. Export `TEST_CONTEXT`,
`TEST_NAMESPACE`, `DRIVER_NAMESPACE`, `TEST_NODE`, `TEST_PVC`, `BEFORE_IMAGE`,
`AFTER_IMAGE`, `BEFORE_CLIENT`, and `AFTER_CLIENT`. Image references must be
immutable, complete flavor-specific references; clients are actual module
identities, not package versions.

Set `UPGRADE_SCRIPT` and `ROLLBACK_SCRIPT` to reviewed executable files that
perform the real extension, Helm, or manifest operation. Each receives the
explicit context and driver namespace as its two arguments. Hooks must preserve
the test workloads and use only approved resources; Azure hooks must specify
their subscription explicitly. Do not substitute `kubectl set image` for testing
an installer's real path. The rollback hook must select a qualified reverse-skew
configuration; an ordinary Helm rollback may not have such a configuration.

Run `bash test/long-haul/client-upgrade-test.sh` and retain its output with the
release's exact versions and hook scripts. It deletes only its two named test
pods and retains checksum evidence under a run-specific directory on the test
PVC. It never deletes the PVC or backing filesystem. This single-node test does
not replace multi-node partial-adoption rollback, API/Lease failure injection,
kernel replacement, or actual extension auto-upgrade qualification.

The original consumer alone seeds the payload/checksum; later consumers must
find and verify that evidence. Progress checks require the same writer's counter
to advance within a 60-second observation window, including during installer
hooks. Each inspection call is additionally capped at 15 seconds. Sampling
detects sustained stalls, not every brief pause or a zero-latency guarantee.
Hooks have a 30-minute bound. Cleanup uses API-enforced Pod UID preconditions,
including on failure; unknown create outcomes are left for manual inspection.

## SHA-less, upgradable packages

This implementation retains the current exact-build packages. SHA-less package
names do not imply permission to install any newer package in a Lustre base
version. Pin an approved AMLFS patch/build and package revision for the selected
OS, architecture, and running kernel. Package identity, installed module identity,
and loaded module identity are different observations.

A future resolver must map the publisher's package/version metadata to the
actual module build, select only an approved candidate, and freeze that exact
target during an attempt. A newer package discovered at container startup does
not itself authorize unloading a busy module or broadening supported skew.
Implementing that resolver is deferred until the SHA-less naming, dependency,
identity, retention, and test-artifact contracts exist. No speculative resolver or
floating "latest" package updater is included here.
