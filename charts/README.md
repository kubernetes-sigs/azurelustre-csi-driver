# Install Azure Lustre CSI Driver with Helm 3

## Released chart versions

| Chart version | Driver image family |
| --- | --- |
| 0.7.0 | v0.7.0 |
| 0.6.0 | v0.6.0 |

Install only versions listed above. To see every chart tag currently published to the
registry — including pre-release and customer-hidden preview tags that are **not**
supported for general install — list them directly:

    curl -s https://mcr.microsoft.com/v2/microsoft.azuremanagedlustre/azurelustre-csi-driver/tags/list | jq -r '.tags[]'

## Install a released chart

Released charts are OCI artifacts in MCR. Set `CHART_VERSION` to the exact Helm
chart version (for example: `0.7.0`) listed under [Released chart versions](#released-chart-versions).
The chart version is also its immutable OCI tag. The table maps it to the
independent driver image family selected by `image.tag`; `appVersion` reports
that driver release as informational metadata.

    CHART_VERSION=0.7.0
    helm install azurelustre --wait \
      oci://mcr.microsoft.com/microsoft.azuremanagedlustre/azurelustre-csi-driver \
      --namespace kube-system --create-namespace \
      --version "${CHART_VERSION}"

## Install snapshot (latest development)

Use the in-repo `latest` chart (unreleased development branch content):

    helm install azurelustre ./charts/latest/azurelustre-csi-driver --namespace kube-system --create-namespace

The chart uses the unreleased `latest` image by default.

## Install from working copy

    helm install azurelustre ./charts/latest/azurelustre-csi-driver --namespace kube-system

## Upgrade

An in-place upgrade preserves existing PVCs and PVs and does not run the
pre-delete hook. Do not remove volume objects merely to upgrade the driver.
For manifest installations, follow the [upgrade-in-place
instructions](../docs/install-csi-driver.md#install-with-kubectl) instead of
uninstall/reinstall.

Keep `csidriver.name` equal to the existing driver/PV identity during an upgrade.
The chart now supplies it to the controller and nodes as well as Kubernetes
objects and the uninstall guard. If an older installation used explicit
`--drivername` arguments, align the chart setting with that existing identity;
matching arguments remain valid, but conflicting arguments fail rendering.
See [Driver Identity](../docs/driver-parameters.md#driver-identity). Changing
the name is not a volume-preserving migration.

> [!IMPORTANT]
> **Stop every workload using Lustre on the affected nodes before upgrading.** An
> upgrade restarts the node pods. If the release changes the Lustre client
> version, the new kernel modules can only load once the old ones are unloaded,
> and the kernel refuses to unload them while any Lustre filesystem is mounted.
> Drain or scale down every pod holding a Lustre volume first, and **wait until
> the volumes are actually unmounted before upgrading** -- deleting a pod returns
> before the kubelet has finished unmounting its volumes, and an upgrade started
> in that window hits a mount that is still going away.

    CHART_VERSION=0.7.0
    helm upgrade azurelustre --wait \
      oci://mcr.microsoft.com/microsoft.azuremanagedlustre/azurelustre-csi-driver \
      --namespace kube-system \
      --version "${CHART_VERSION}"

Or from local chart:

    helm upgrade azurelustre ./charts/latest/azurelustre-csi-driver --namespace kube-system

If Lustre volumes are still mounted when the new node pods start and the release
changes the client version, the upgrade does not take effect on those nodes: the
old client stays resident, mounts keep using the old version, and the
`lustre-loader` container logs a `WARNING` naming both versions. Stop the
workloads and restart the node pods to complete the upgrade.

When upgrading from a chart without [Geneva logging](#logs-only-geneva-extension-integration),
`--reuse-values` can omit the new `logging.geneva` and `logging.collector`
defaults. In that case, package-default logging stays off and an explicit
`logging.enabled=true` on Azure public cloud fails to render. Use
`--reset-then-reuse-values` if your Helm version supports it, or reapply your
settings without `--reuse-values`.

## Uninstall

### Scope and prerequisites

The pre-delete guard is enabled by default. It blocks uninstall while any PV's
`spec.csi.driver` matches `csidriver.name`, cluster-wide and in any PV phase,
including static and retained volumes. It cannot detect a `CreateVolume`
operation before its PV exists. It fails closed if the check cannot run.

These Bash examples require `kubectl` and Helm 3.7+. Confirm the context and use
the installed release's namespace and driver name:

    kubectl config current-context
    RELEASE=azurelustre
    NAMESPACE=kube-system
    DRIVER=azurelustre.csi.azure.com
    kubectl get csidriver "${DRIVER}"

### Safe teardown procedure

For an in-place upgrade that preserves PVCs/PVs, use [Upgrade](#upgrade) instead.

1. **Stop provisioning and workloads.** Pause automation that recreates PVCs or
   pods. Wait for unmounts and in-flight provisioning to finish. Keep the driver
   running until volume cleanup completes.

2. **Check PVs and decide what data to keep.** This query lists matching PVs,
   their claims, reclaim policies, and phases:

       kubectl get pv -o "jsonpath={range .items[?(@.spec.csi.driver==\"${DRIVER}\")]}{.metadata.name}{\"\t\"}{.spec.claimRef.namespace}{\"/\"}{.spec.claimRef.name}{\"\t\"}{.spec.persistentVolumeReclaimPolicy}{\"\t\"}{.status.phase}{\"\n\"}{end}"

   A failed query or an incorrect `DRIVER` value is not proof that no PVs exist.

   | Intended outcome | Before deleting the PVC |
   | --- | --- |
   | Delete dynamically provisioned storage | Confirm deletion is intended: the PV's `Delete` reclaim policy deletes the backing AMLFS filesystem and its data. |
   | Preserve dynamically provisioned storage | Set and verify `Retain` on the **existing PV** first. |
   | Preserve a static filesystem | Use `Retain` and save the filesystem mapping for reattachment. Do not delete the Azure filesystem to clear the guard. |

   To change an existing PV's policy, follow [Kubernetes' reclaim-policy
   instructions](https://kubernetes.io/docs/tasks/administer-cluster/change-pv-reclaim-policy/).
   Changing the StorageClass alone does not update existing PVs.

3. **Complete volume cleanup.** Delete only the selected PVCs. With `Delete`,
   wait for backend deletion and the PV to disappear; see [dynamic volume
   deletion](../docs/dynamic-provisioning.md#delete-the-volume). With `Retain`,
   save the filesystem mapping and delete the remaining PV object after its
   claims and consumers are gone. The filesystem remains and continues to incur
   charges; use [static provisioning](../docs/static-provisioning.md#option-2-use-pv)
   to reattach it later.

   Investigate stuck PV/PVC finalizers with the driver still installed; do not
   strip them to force cleanup. Re-run the inventory query until it succeeds
   with no matching PVs.

4. **Uninstall.** For a direct Helm installation:

       helm uninstall "${RELEASE}" -n "${NAMESPACE}" --wait --timeout 6m

   Keep the timeout longer than the hook Job deadline (default five minutes).
   For a manifest installation, run `./deploy/uninstall-driver.sh` from the
   matching checkout; it targets the default driver in `kube-system`, not the
   variables above. For an [Azure-managed extension](#azure-managed-extensions),
   use the extension deletion path instead.

5. **Verify removal.** For direct Helm:

       helm list -n "${NAMESPACE}" --all --filter "^${RELEASE}$"
       kubectl get deployments,daemonsets,pods -n "${NAMESPACE}" \
         -l "app.kubernetes.io/instance=${RELEASE}"
       kubectl get csidriver "${DRIVER}" --ignore-not-found

   The release and driver resources should be absent; API errors are not
   absence. If [Geneva logging](#logs-only-geneva-extension-integration) was
   enabled, allow for the exporter's 210-second termination grace period
   before treating a terminating pod as stuck. Also confirm the intended
   filesystem deletion or retention.

### Troubleshoot a blocked uninstall

After a failed hook, Helm may leave the release in `uninstalling` without removing
the driver. Inspect the hook before retrying:

    GUARD_SELECTOR="app.kubernetes.io/instance=${RELEASE},app.kubernetes.io/component=predelete-guard"
    helm status "${RELEASE}" -n "${NAMESPACE}"
    kubectl get jobs,pods -n "${NAMESPACE}" -l "${GUARD_SELECTOR}" -o wide
    kubectl describe jobs -n "${NAMESPACE}" -l "${GUARD_SELECTOR}"
    kubectl describe pods -n "${NAMESPACE}" -l "${GUARD_SELECTOR}"
    kubectl logs -n "${NAMESPACE}" -l "${GUARD_SELECTOR}" \
      -c predelete-guard --tail=-1

**Save diagnostics before retrying.** Failed Jobs expire after
`preDeleteGuard.ttlSecondsAfterFinished` (default 300 seconds) from completion;
retrying replaces them. Pods/logs can disappear sooner on deadline expiry, so capture
Job events too. Successful hook Jobs are deleted immediately.

| Observation | Action |
| --- | --- |
| `found ... PersistentVolume(s) still using CSI driver ...` | Follow the teardown steps for the named PVs. Unmounting alone is insufficient. |
| `Forbidden` or PV-list errors | Restore API access. The hook ServiceAccount needs cluster-wide `list` on `persistentvolumes`; supply it yourself when `rbac.create=false`. Azure `Contributor` is not Kubernetes RBAC. |
| `ImagePullBackOff` | Check registry access and credentials for the selected `-noble` image. The hook inherits `image.pullPolicy` (default `Always`). |
| Pending or missing pods | Check pod/Job events for scheduling, admission, ServiceAccount, quota, or priority-class failures. |
| Unknown `--pre-delete-check` flag | Use a matching chart and driver image. |
| API timeout or Job deadline exceeded | Check connectivity and scheduling. `checkTimeout` (default `30s`) and `activeDeadlineSeconds` (default `300`) are separate from Helm's timeout. |

Fix the cause, confirm the PV inventory is empty, then retry **ordinary**
`helm uninstall`. Do not delete Helm release secrets to clear the status.

If an incompatible image leaves the release `uninstalling`, Helm may refuse an
upgrade to change it. Involve the installation owner before using an
[emergency bypass](#emergency-bypasses).

A `--wait` timeout can occur after deletion starts. Use step 5 to check what remains.

### Emergency bypasses

Bypassing can strand mounts, PVs, and billable filesystems. Obtain the installation
owner's approval and complete all teardown checks manually first.

- **Direct Helm:** `helm uninstall "${RELEASE}" -n "${NAMESPACE}" --no-hooks`
  skips **all** hooks; inspect `helm get hooks "${RELEASE}" -n "${NAMESPACE}"` first.
  Alternatively, apply `preDeleteGuard.enabled=false` to the installed release
  before uninstalling, following the [upgrade precautions](#upgrade).
- **Manifest installation:** `./deploy/uninstall-driver.sh --force` bypasses
  the script's PV query.

### Azure-managed extensions

> [!CAUTION]
> The guard cannot preserve the Azure extension resource: Azure deletes it before
> agents remove the Helm release asynchronously. Complete the teardown checks
> before [deleting the extension](https://learn.microsoft.com/azure/aks/deploy-extensions-az-cli#delete-extension-instance).

`az k8s-extension delete --force` is **not** a Helm hook bypass; it can leave
the release and driver workloads unmanaged.

**Deleting AKS:** Complete volume cleanup while the driver is still running;
the guard cannot block cluster deletion. Verify backing AMLFS resources
separately, since filesystems outside the deleted resource groups can remain
billable. `Retain` does not protect a filesystem from Azure resource-group deletion.

## Tips

- Dry run rendering: `helm template test ./charts/latest/azurelustre-csi-driver -n kube-system | less`
- Always pull the CSI driver image: `--set image.pullPolicy=Always`

## Chart configuration

> [!WARNING]
> `image.tag` and `node.<flavor>.lustreClient.*` are exposed for debugging and
> hotfixes only. Each chart release is validated with a specific driver image
> family and Lustre client version together, and overriding either on its own
> breaks that pairing. Do not set them unless Microsoft support directs you to.

The chart manages the `csi-provisioner` arguments as part of the supported
driver configuration. In particular, it preserves the complete PVC UID in
dynamically provisioned volume names by setting
`--volume-name-uuid-length=-1`.

CSI sidecars use unnumbered release tags from the DALEC-backed
`mcr.microsoft.com/oss/v2/` namespace. These tags track the latest packaged
revision of the same upstream release, including base-image rebuilds, without
pinning the chart to a numbered `-N` rebuild tag. With
`sidecars.pullPolicy: Always`, each container start resolves the current rebuild.
Running containers are not updated until they restart.

Controller replicas coordinate through a leader-election Lease in the release
namespace. The controller service account can manage Leases only in that
namespace; its cluster-wide volume provisioning permissions are unchanged.
The Lease namespace does not limit which namespaces the controller serves.

Install only one Azure Lustre CSI driver per cluster. Installing another copy in
a different namespace does not isolate it: each copy can elect its own leader
while sharing the same cluster-wide driver identity and node socket paths.

Key configurable parameters and defaults from the version-neutral source
`values.yaml`. The release pipeline replaces `image.tag` with the selected
driver image family when it packages a chart:

| Parameter | Description | Default |
| --- | --- | --- |
| `image.repository` | Driver image repository | `mcr.microsoft.com/oss/v2/kubernetes-csi/azurelustre-csi` |
| `image.tag` | Driver image family base; OS-specific templates append a flavor suffix | `latest` |
| `image.pullPolicy` | Driver image pull policy | `Always` |
| `sidecars.pullPolicy` | Pull policy for the CSI provisioner, liveness probe and node registrar, not Geneva containers | `Always` |
| `sidecars.provisioner.repository` | csi-provisioner sidecar image | `mcr.microsoft.com/oss/v2/kubernetes-csi/csi-provisioner` |
| `sidecars.provisioner.tag` | csi-provisioner image tag | `v5.3.0` |
| `sidecars.provisioner.healthPort` | csi-provisioner leader-election health port | `29761` |
| `sidecars.livenessProbe.repository` | liveness probe image | `mcr.microsoft.com/oss/v2/kubernetes-csi/livenessprobe` |
| `sidecars.livenessProbe.tag` | liveness probe image tag | `v2.20.0` |
| `sidecars.nodeDriverRegistrar.repository` | node-driver-registrar image | `mcr.microsoft.com/oss/v2/kubernetes-csi/csi-node-driver-registrar` |
| `sidecars.nodeDriverRegistrar.tag` | node-driver-registrar image tag | `v2.18.0` |
| `sidecars.nodeDriverRegistrar.healthPort` | node-driver-registrar HTTP health port | `29764` |
| `controller.replicas` | Controller replicas | `2` |
| `controller.priorityClassName` | Controller pod priority class | `system-cluster-critical` |
| `controller.tolerations` | Controller pod tolerations (control-plane taints only; does not tolerate `CriticalAddonsOnly`) | control-plane `master`/`controlplane`/`control-plane` |
| `controller.extraArgs` | Extra args passed to controller driver | `["-v=5"]` |
| `node.priorityClassName` | Node pod priority class | `system-node-critical` |
| `node.tolerations` | Node DaemonSet tolerations. Tolerates common AKS user-pool taints (spot, GPU) but **not** `CriticalAddonsOnly`, so the plugin stays off reserved/tainted system pools. Overriding **replaces** this set — for custom-tainted Lustre pools, include the spot/GPU entries you still need. | spot + `sku=gpu` + `nvidia.com/gpu` |
| `node.updateStrategy.maxUnavailable` | Max node pods unavailable during a rolling update | `10%` |
| `node.jammy.lustreClient.version` | Lustre client version for jammy flavor | `2.15.8` |
| `node.jammy.lustreClient.shaSuffix` | Lustre client SHA suffix for jammy flavor | `39-g2d32b59` |
| `node.noble.lustreClient.version` | Lustre client version for noble flavor | `2.17.0` |
| `node.noble.lustreClient.shaSuffix` | Lustre client SHA suffix for noble flavor | `28-gc7c975e` |
| `node.azurelinux3.lustreClient.version` | Lustre client version for azurelinux3 flavor | `2.17.0` |
| `node.azurelinux3.lustreClient.shaSuffix` | Lustre client SHA suffix for azurelinux3 flavor | `28-gc7c975e` |
| `node.extraArgs` | Extra args passed to node driver | `["-v=5"]` |
| `rbac.create` | Create RBAC resources | `true` |
| `csidriver.name` | CSIDriver name | `azurelustre.csi.azure.com` |
| `csidriver.fsGroupPolicy` | FSGroupPolicy | `File` |
| `preDeleteGuard.enabled` | Block Helm uninstall while matching PersistentVolumes exist or the check cannot complete | `true` |
| `preDeleteGuard.imagePullPolicy` | Override the hook Job image pull policy; empty inherits `image.pullPolicy` | `""` (inherits `Always`) |
| `preDeleteGuard.checkTimeout` | Kubernetes API timeout for the guard process | `30s` |
| `preDeleteGuard.priorityClassName` | Priority class for the hook Job | `system-cluster-critical` |
| `preDeleteGuard.activeDeadlineSeconds` | Overall hook Job deadline | `300` |
| `preDeleteGuard.ttlSecondsAfterFinished` | TTL for a finished (completed or failed) hook Job; successful hooks are also deleted by Helm | `300` |
| `IsWorkloadIdentityEnabled` | Enable controller workload identity | `Disabled` |
| `IdentityClientId` | Workload identity client ID (required when enabled) | `""` |
| `IdentityTenantId` | Optional cross-tenant workload identity tenant ID | `""` |
| `paths.kubelet` | Host kubelet path | `/var/lib/kubelet` |
| `paths.kubernetes` | Host Kubernetes config path | `/etc/kubernetes` |
| `paths.dev` | Host /dev path | `/dev` |
| `paths.osRelease` | Host OS release file | `/etc/os-release` |
| `imagePullSecrets` | Image pull secrets for the CSI workloads and pre-delete guard, not Geneva workloads | `[]` |
| `logging.enabled` | Request [Geneva logging](#logs-only-geneva-extension-integration) (`true`), opt out (`false`), or use the package default (`null`) | `null` |
| `logging.geneva.replicas` | Number of MDSD exporter pods, independent of node count (minimum `1` when enabled) | `2` |
| `logging.geneva.fluentForwardPort` | Internal Fluent Forward TCP port (`1`–`65535`), excluding `8888`, `8889`, `9999` and any alternate token adapter listener, forwarding or health ports | `8130` |
| `logging.geneva.source` | Forward tag matching the Geneva dynamic source; fixed in managed packages | `k8scontainers` |
| `logging.geneva.tolerations` | Exporter tolerations | control-plane `master`/`controlplane`/`control-plane` |
| `logging.collector.tolerations` | Additional collector tolerations, combined with the controller and node tolerations | `[]` |
| `logging.collector.image.pullPolicy`, `logging.geneva.image.pullPolicy` | Fluent Bit and MDSD image pull policies, independent of the CSI image settings | `IfNotPresent` |

For all chart defaults, see [values.yaml](latest/azurelustre-csi-driver/values.yaml).

### Logs-only Geneva extension integration

#### When logging runs

This section applies to charts containing
[files/geneva.yaml](latest/azurelustre-csi-driver/files/geneva.yaml).
The `0.7.0` release shown above predates these templates.
The package and `Azure.Cluster.Cloud` determine the default, not the command
used to install it. `logging.enabled=false` (including the string `"false"`
from AKS) always opts out.

| Cloud and chart | Default (`null`) | `logging.enabled=true` |
| --- | --- | --- |
| `AzurePublicCloud`, source chart without `files/geneva-profile` | Off | Requested; supply a destination |
| `AzurePublicCloud`, managed package with `files/geneva-profile` | Requested | Requested |
| Sovereign, unknown or missing cloud, either chart | Off | Off |

**Off** renders no Geneva resources, including no status ConfigMap.
**Requested** still requires valid AKS metadata. If a required field is missing
or fails the chart's checks, CSI still renders. The only telemetry resource is
`<fullname>-telemetry-status`, a ConfigMap with `enabled: "false"` and a
`reason` naming the affected fields, not their values. Its absence does not
prove delivery.

The managed package selects a route through `files/geneva-profile`: `test`
for dev and preview prereleases, `production` for stable releases (including
hidden versions). The chart does not infer the route from its version. A
profile fixes the destination, Geneva Configuration Service (GCS) revision,
source and digest-pinned Fluent Bit and MDSD images.

Without a profile, opt in with `logging.enabled=true` and set `environment`,
`account`, `namespace` and `configVersion` under `logging.geneva`. Standalone
installs still need the AKS metadata, token adapter and access to the
destination. Once the metadata checks pass, invalid settings or conflicting
managed overrides can fail rendering.

#### Identity and permissions

Logging requires `Azure.Cluster.ResourceId` (the native AKS cluster ARM ID),
`Azure.Cluster.Region`, `Azure.Extension.ResourceId` (an extension under that
cluster), `Azure.Identity.isEnabled=true` and the AKS token adapter.
`logging.geneva.region` and `logging.geneva.extensionResourceId` can supply
missing values but must match the platform values when both are set.
If supplied, `Azure.Extension.Name` must match the extension ID and
`Azure.Identity.Type` must be `AKSCreated`. The adapter supplies tokens
independently of the CSI controller's workload identity.

For log queries, `Tenant` is the cluster subscription ID, `Role` is derived
from the lowercase cluster ARM ID with `/` replaced by `_`, and `RoleInstance`
is `<namespace>.<exporter-pod>`. Unsupported role characters are replaced
with `-` and a hash suffix is added. The log records retain the original
cluster and extension resource IDs.

The chart checks that `Azure.Identity.MSIAdapterYaml` supplies one container
with an image. If present, `command` and `args` must be lists of strings,
`imagePullPolicy` a string, and `livenessProbe`, `resources` and
`securityContext` mappings. AKS owns the contents. The chart supplies the
container name and `restartPolicy: Always`; the injected YAML must omit
`restartPolicy`. The chart does not validate the full Kubernetes schema.

With `rbac.create=false` (YAML boolean), the chart still creates both telemetry
ServiceAccounts. Preprovision these grants:

| ServiceAccount | Required access |
| --- | --- |
| `<fullname>-geneva-collector` | `get`, `list`, `watch` on pods in the release namespace |
| `<fullname>-geneva-mds` | `get`, `watch` on Secrets named `extensions-aad-msi-token` across namespaces. The adapter uses the AKS-managed copy in `kube-system`. |

#### Collection and redaction

Fluent Bit runs as a separate DaemonSet on eligible Linux nodes, excluding
virtual nodes. It checks the release namespace, pod labels and container name
before forwarding stdout or stderr. Missing selection metadata causes a drop,
not a filename-only fallback. Approved containers are `azurelustre` and
`liveness-probe` on both workloads, `csi-provisioner` on the controller, and
`lustre-loader` and `node-driver-registrar` on the supported node flavors.

Fluent Bit joins CRI fragments before redaction. For joins and gaps in tail offsets
(including after a restart), the collector checks the selected log file for
a complete message on the same stream. It looks back at most 64 KiB and reads
up to 32 KiB for the final frame. It drops unverifiable or parser-truncated
messages rather than exporting individual fragments. Complete messages carry
numeric severity, source metadata and whole-second CRI event time. The
`geneva_source_rejections` and `geneva_message_rejections` filter counters
distinguish rejected sources from rejected messages.

[geneva-redaction.lua](latest/azurelustre-csi-driver/files/geneva-redaction.lua)
replaces recognized credential values: SAS signatures, account, access and API keys,
password, secret, token and credential fields, authorization headers, cookies,
bearer tokens, JWTs, URL passwords and private keys. Names, paths, IP addresses
and Azure resource IDs are kept for troubleshooting. ASCII control characters other
than tab appear as `\xNN`. After redaction, oversized messages are cut at a
UTF-8 boundary within 16,384 bytes, then a space and `[truncated]` are appended.

#### Workloads and rollout

No telemetry container runs inside a CSI pod. Fluent Bit runs as root to read
the read-only `/var/log` mount. A separate Deployment runs MDSD as UID/GID
65532. Both containers have read-only root filesystems and drop all Linux
capabilities. These restrictions do **not** apply to the AKS-injected
`addon-token-adapter` in the exporter pod, which has its own security context.

The collector sends plaintext Fluent Forward traffic to an internal ClusterIP
Service. The ingress NetworkPolicy allows the release's collectors on the
configured TCP port. It requires an enforcing CNI and does not encrypt traffic.

The chart creates a cluster-scoped PriorityClass `<namespace>.<fullname>-geneva`
(prefixed with `amlfs-` for names starting with `system-`). Its value, 10,
is above default-priority pods and below the CSI defaults.
`preemptionPolicy: Never` prevents telemetry pods from preempting running workloads. Exporters
spread across nodes when possible. Only the CSI controller has a
PodDisruptionBudget: a drain can evict all exporters without waiting for
replacements, temporarily pausing export.

Both telemetry workloads use `maxUnavailable: 100%`. Helm 3 `--wait` does
not require ready telemetry pods, but it still waits for updated collectors
to be scheduled on all eligible nodes. Admission or scheduling failures can
therefore affect the release. Helm 4's default status-based wait also requires
telemetry readiness.

#### Delivery and opt-out

Delivery is best effort. Each collector keeps its tail checkpoints and queue
in a pod-local `emptyDir`. Both survive collector container restarts. During an
exporter outage the queue retains up to 32 MB, then drops the oldest chunks
and counts dropped records in `fluentbit_output_dropped_records_total`.
Changing only the exporter destination does not clear a surviving collector's
queue.

Fluent Bit disables connection reuse (`net.keepalive Off`) so each batch can
reach a ready exporter as Service endpoints change. Removing an endpoint
alone does not redirect an established TCP connection.

On graceful pod deletion, the MDSD `preStop` hook waits 180 seconds within
the pod's 210-second grace period. The AKS token adapter runs as a native
sidecar until MDSD exits. This gives scheduled uploads time to finish; it
does not force a flush. Kubernetes 1.30 and later use the native sleep action.
On 1.29 the exporter image must provide `/bin/sleep`. MDSD startup and
liveness probe failures use a shorter 30-second grace period because a
container restart retains the spool.

MDSD persists events in a 256 MiB `emptyDir` per exporter. Persisted events
can survive a container restart, not pod replacement. A successful Forward
send does not confirm delivery to Geneva. The Geneva configuration controls
the upload interval and soft disk quota; leave room below the volume limit
for temporary files. MDSD starts applying backpressure at 384 MiB of tracked
allocations, below the default 600 MiB container limit.

**Opting out stops collection, not local log retention.** Disabling logging
removes the release's telemetry resources. Replacing a collector pod, including
on a collector configuration rollout, loses its queue and checkpoints. A new
collector reads retained files from the beginning. This can replay previously
exported messages and, on re-enabling logging, messages written while it was off.

For development details see repository root `README.md` and docs in `docs/`.
