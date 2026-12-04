# Upgrade the Azure Lustre CSI driver on AKS

Starting with release 1.0.0, **leave your workloads, PersistentVolumeClaims
(PVCs), and PersistentVolumes (PVs) in place** for a compatible minor or patch
update within the same major version. Use the method that installed the driver:
[AKS extension](#aks-managed-extension), [Helm](#direct-helm-installation), or
[manifests](#manifest-installation). Keep the same namespace and CSI driver name.

If you are moving **from 0.x to 1.x**, do not use an in-place update. Follow
the [clean migration procedure](#migrate-from-0x-to-1x) instead. For updates
within 0.x, follow the instructions for those releases; v0.7.0 and earlier
do not replace a client automatically when a node becomes idle.

The [design and qualification contract](client-upgrade-design.md) covers version
skew, urgent fixes, rollback, kernel upgrades, and exact-build packaging.

## What happens to mounts?

The **CSI driver** runs in Kubernetes pods. The **Lustre client** that serves
file I/O runs in each worker's Linux kernel. Updating the pods and changing
the kernel module are separate steps.

- **During the rollout:** Kubernetes replaces node pods whose template changed.
  By default, up to 10% can be unavailable per OS-specific DaemonSet; this
  is not a cluster-wide limit.
  Existing application mounts keep working. A pod that needs a new mount may
  wait or report `FailedMount` while its node plugin is restarting. Kubelet
  retries the same pod after the driver registers; you do not need to recreate it.
- **If the client build is unchanged:** There is no new kernel build to
  activate and no need to drain or reboot nodes.
- **If the release targets a different compatible build:** A busy worker keeps
  using its healthy, loaded client for both existing and new mounts. Once the
  replacement package is ready, the loader switches automatically after the
  last Lustre mount on that worker is gone and local cleanup has finished.
  A read-only archive mounted around the clock can keep that worker on the
  old build indefinitely. Other healthy workers keep serving mounts and
  switch their kernel clients one at a time when idle.

The node drivers share one Lease in the installation namespace. Helm and the
AKS extension use the chart's release-specific full name followed by
`-client-upgrade`; static manifests use `csi-azurelustre-client-upgrade`.
The `azurelustre` container in any node DaemonSet shows the exact name in
`AZURELUSTRE_CLIENT_UPGRADE_LEASE_NAME`. Keep the release name and chart naming
overrides unchanged during an in-place upgrade.

Only one voluntary replacement of a healthy running
client can be in progress across all OS flavors. While waiting, a worker
continues to serve its compatible client. No worker is cordoned. Cold startup,
pod rollouts, and unrelated node or package failures are not counted as upgrades.
A failed switch holds its slot until the loader verifies recovery; a TTL or a
pod restart is not evidence that a module switch finished.

Inspect `.spec.holderIdentity` on that Lease for the node name, Node UID, boot
ID and attempt ID. On a new boot of the same Node the restarted driver can
release its old claim. If a holder is permanently lost, confirm its machine
has been retired and cannot resume before an administrator clears that exact
claim. Never delete or reset a live holder to expedite an upgrade. Installations
supplying their own RBAC must allow the node ServiceAccount to `get` and
`update` this named Lease; the loader does not receive API credentials.

When it prepares a new client, the loader also tries to download the kmod for
the **exact build currently loaded**, for this OS and running kernel. A missing
or withdrawn previous package does not block the target. Availability is checked
when the package is downloaded; the loader does not recheck the repository during
an offline recovery. The release's exact supported-module list, not the package's
base Lustre version, determines whether new mounts and fallback are allowed. For a compatible
switch, if the healthy previous client was unloaded and the target cannot be
loaded or verified, the loader tries that previous kmod without overwriting
the target package. A verified restoration reopens mounts, releases the Lease,
and delays the next target attempt for at least five minutes. Check the loader
log and the **loaded** build; a successful fallback is not adoption of the fix.
The extra files are temporary in the loader container, not cached on the node
or shared across replacement pods. An interrupted attempt retries the target.

A completed rollout means the driver pods have updated, **not** that every
worker is running a kernel fix. For a time-sensitive fix,
[verify the loaded build on each worker](#verify-an-upgrade).

## Choose the release

Compare the installed and target **extension versions** (AKS), **chart versions**
(Helm), or **manifest releases** (install script). Do not use the driver image
tag or Lustre module version to decide whether you can upgrade in place.
Choose a published target for your installation; example version numbers below
do not indicate release availability.

| Installed and target releases | What to do |
| --- | --- |
| Compatible patches or minors in the same major, starting with 1.0.0 | Upgrade directly with the existing installation method below. You may skip intermediate compatible releases. |
| 0.x to 1.x | Schedule a maintenance window for a [clean driver migration](#migrate-from-0x-to-1x). |
| Any other change of major | Follow the migration instructions for that specific release pair. A major change requires explicit action, but not every major change requires reinstalling. If there is no supported procedure, stop before changing the driver. |
| Unknown installed release, or a development snapshot and a published release | Identify the existing installation first. The chart and manifest installer reject an unidentified release or a snapshot-to-release crossing in either direction. Do not edit version labels to bypass the check. |

If the `CSIDriver` was deleted, a compatible Helm upgrade or AKS extension
reconciliation recreates it automatically. The chart checks the installed
chart version and CSI driver name on the release's controller Deployment.
Without that evidence it stops rather than treating the upgrade as a fresh install.

## AKS-managed extension

Azure owns the installation if this cluster has a `microsoft.azuremanagedlustre`
extension instance. **Use `az k8s-extension`, not `helm upgrade`**, even if
you can see the underlying Helm release. List the instances on the intended
cluster and find the extension type, instance name, installed version, and
update policy:

```bash
az k8s-extension list --subscription '<subscription>' --resource-group '<resource-group>' \
  --cluster-type managedClusters --cluster-name '<cluster>' \
  --query '[].{Instance:name,Type:extensionType,Installed:currentVersion,State:provisioningState,Mode:autoUpgradeMode,LegacyAuto:autoUpgradeMinorVersion,Train:releaseTrain}' -o table
```

The release train (normally `stable`) selects **which releases Azure offers**.
The documented CLI update flag controls automatic minor/patch installation:

| `--auto-upgrade-minor-version` | Policy |
| --- | --- |
| `true` | Permit offered compatible minor/patch updates. |
| `false` | Select an exact published extension version manually. |

Major updates require explicit selection and supported migration. The AKS cluster
and node-image upgrade channels do not set this extension policy.
To see what you can install:

```bash
az k8s-extension extension-types list-versions-by-cluster --extension-type microsoft.azuremanagedlustre \
  --subscription '<subscription>' --resource-group '<resource-group>' \
  --cluster-type managedClusters --cluster-name '<cluster>' --release-train '<release-train>'
```

To install a specific compatible version and keep it pinned:

```bash
az k8s-extension update --subscription '<subscription>' --resource-group '<resource-group>' \
  --cluster-type managedClusters --cluster-name '<cluster>' --name '<extension-instance>' \
  --auto-upgrade-minor-version false --version '<published-extension-version>'
```

To enable automatic updates instead, set the policy without passing a version:

```bash
az k8s-extension update --subscription '<subscription>' --resource-group '<resource-group>' \
  --cluster-type managedClusters --cluster-name '<cluster>' --name '<extension-instance>' \
  --auto-upgrade-minor-version true
```

These examples use the [documented Azure CLI flags](https://learn.microsoft.com/cli/azure/k8s-extension#az-k8s-extension-update).
They do not configure a patch-only policy. A newer REST `autoUpgradeMode`
property is not evidence that the CLI accepts `--auto-upgrade-mode`.
Rerun the list command after the update. When Azure reports `Succeeded` and
the intended **installed** version, [verify the nodes](#verify-an-upgrade).

## Direct Helm installation

Use this path only if you installed the release with Helm yourself. In the
intended Kubernetes context, `helm list -A` shows the installed release name,
namespace, and chart version. Select an exact, compatible target from the
[published chart versions](../charts/README.md#released-chart-versions). Preserve
your installation settings, especially the [CSI driver identity](./driver-parameters.md#driver-identity)
used by existing PVs. Apply your reviewed values file; omit the `--values`
line if the installation uses chart defaults.

```bash
helm upgrade '<existing-release-name>' \
  oci://mcr.microsoft.com/microsoft.azuremanagedlustre/azurelustre-csi-driver \
  --namespace '<existing-namespace>' --version '<target-chart-version>' \
  --values '<installation-values.yaml>' \
  --wait
```

For a connected preview, add `--dry-run=server`; a local render cannot inspect
the installed release. Check the resulting chart version with `helm list` in
the release namespace, then [verify the nodes](#verify-an-upgrade).

## Manifest installation

Use the install script only for a driver originally installed from manifests.
Confirm your `kubectl` context and inspect the installed manifest version:

```bash
kubectl get csidriver azurelustre.csi.azure.com \
  -o 'jsonpath={.metadata.labels.app\.kubernetes\.io/version}{"\n"}'
```

From a checkout of the **target release**, use its installer and the **original
namespace**. If the installation uses a custom entrypoint, pass
`--custom-entrypoint <file>` before `local` to keep it; omitting the option
selects the built-in entrypoint.

```bash
NAMESPACE='<existing-namespace>' ./deploy/install-driver.sh local
```

The script checks the installed release, applies the manifests and waits for
the rollout. Applying raw YAML skips the version check. Do not use the script
or `kubectl edit` to update a Helm or extension installation.

## Verify an upgrade

1. **Verify the driver rollout.** In the installation namespace, check that the
   node DaemonSets have finished rolling out and their desired workers are
   ready. Keep existing applications running. A fresh pod using a known Lustre
   volume should mount it and perform I/O after its driver registers.

   ```bash
   kubectl rollout status daemonset -n '<driver-namespace>' -l app=csi-azurelustre-node --timeout=10m
   ```

2. **Verify the kernel fix separately.** Use the [per-node client check](./csi-debug.md#check-loaded-client-versions).
   Compare **loaded** with the target build for that worker's OS in the intended
   release. A healthy older client is normal after a compatible rollout. To
   declare a fix active everywhere, account for **every worker expected to serve
   Lustre**. A missing worker, an old driver pod reporting its own target, or
   an `unknown` result is not evidence that the fix is active.

### Read the client status

| Per-node status | What it means and what to do |
| --- | --- |
| `current`, with the expected target | The target client is loaded. Check pod readiness and application I/O separately. |
| `waiting-for-idle` | The replacement is ready. For an ordinary update, let workloads finish naturally. For an urgent fix, move or stop Lustre consumers on **that worker**, prevent new consumers there, and wait for local cleanup. Confirm `current` before resuming them. |
| `target-not-prepared` | The replacement modules are not ready. Check the `lustre-loader` logs and package availability for the node's running kernel. The loader retries; draining cannot supply a missing package. |
| `ready-to-activate` | The target is prepared and the node was idle when checked. Let the loader run its next check; a new mount may have arrived in the meantime. |
| `waiting-for-lease` | The target is prepared. The node driver is waiting for the shared switch slot; a healthy resident client continues to serve. |
| `changing` or `awaiting-verification` | The loader is changing the stack or verifying the target. Kubelet retries new mounts. Check again; if this persists, inspect the loader logs for module or LNet errors. |
| `activation-incomplete` | The switch was interrupted, or the target and any available fallback have not been verified. New mounts retry. Fix the reported load or health-check error; do not clear the marker, reset the Lease, or force an unload. |
| `restored-awaiting-retry` | A previous qualified build was restored and verified after a failed target attempt. The retry delay survives pod replacement on this boot. Check loader logs; the target fix is not active. |
| `unsupported-resident-client` | The loaded build is not in this release's qualified set. Existing mounts and cleanup remain available for a recognized mount layout, but new mounts wait. Follow supported maintenance/migration guidance; do not edit the allowlist to assert untested compatibility. |
| `userspace-or-runtime-not-ready` | The CSI cleanup endpoint may be available, but userspace setup or runtime verification is pending. Inspect the driver logs and readiness probe; do not restart healthy applications to repair package access. |
| `generation-mismatch(recorded/required)` | The loader has not established that this driver can take over the node's mounts. See [blocked startup and stranded mounts](#recover-a-stranded-mount-on-one-node). |
| `usage-unknown` or `unknown` | The check could not establish client use or read the node's status. Check the worker, plugin pod, logs, and your diagnostic permissions. Do not drain a node based on this result. |

**Missing packages:** A node with a healthy compatible module can serve mounts
while the loader retries a missing kernel package, provided the userspace tools
are installed. A node with **no** module loaded, including after a reboot or
an idle unload, needs the kernel package before it can mount. If the userspace
installation itself fails, restore package access; moving workloads will not
repair the installation. For a recognized mount layout the CSI endpoint remains
available for existing-mount retries and unmounts while setup retries; Pod
readiness stays false and new mounts receive a retryable error.

## Migrate from 0.x to 1.x

This transition requires a **clean uninstall and reinstall of the driver**,
not deletion of a filesystem you intend to keep.

1. Stop new provisioning. Coordinate workload shutdown and let the **old
   driver** finish unmounts and pending volume operations before removing it.
2. Inventory every affected PVC, PV and backing filesystem. For data you want
   to keep, save the mapping and verify `Retain` on the **existing PV before
   deleting its PVC**. Deleting a dynamically provisioned claim with a `Delete`
   policy can delete the Azure filesystem and its data. A retained filesystem
   remains billable.
3. Follow the [safe teardown procedure](../charts/README.md#safe-teardown-procedure)
   for the installation owner, including the [extension-specific precautions](../charts/README.md#azure-managed-extensions)
   if Azure manages it. Do not bypass the uninstall guard. It checks for PVs;
   it does not confirm that nodes have finished unmounting.
4. Install the target release, [reattach retained filesystems](./static-provisioning.md#option-2-use-pv),
   and verify mounts and I/O before restarting applications.

## Rollback

Reverting a driver release does **not** instantly revert the modules already
loaded on workers. Some may still use the old build; others may have switched.
Roll back in place only when the release guidance confirms the previous driver
and its userspace tools can both use and unmount the client and mount layouts
now present. Use the original installation method. Do not rely on
`helm rollback` to validate compatibility: it replays stored manifests without
the target chart's upgrade check. Older charts and installers cannot enforce
new checks retroactively. If the release pair is not qualified, keep the
working driver available for cleanup and follow its migration guidance.
Qualification alone does not retrofit an older chart's exact allowlist.
The older release must accept the resident build, either in its packaged policy
or in published, qualified rollback settings applied through the installation
owner. A bare `helm rollback` restores the old values; it does not add those
settings. If the extension cannot apply the required rollback configuration,
schedule maintenance rather than bypassing runtime admission.

## Recover a stranded mount on one node

If the loader cannot confirm that the new driver understands the existing
mounts, it must establish that the client is idle. `Lustre node startup
blocked` means it could not do so. Even if the module version matches, the
new node driver and registrar do not start. Existing I/O is left alone. Check
the loader logs and let the original driver finish any unmounts; do not
delete the node's generation file.

If the workload has stopped, the target is still mounted, **and** the original
driver is no longer available to kubelet, see [recover a stranded mount](./recover-stranded-mount.md).
Check the runbook's supported OS and source release before using it. Leave
healthy workers alone; a client merely waiting for idle does not need recovery.
