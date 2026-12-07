# Recover a stranded Lustre mount on one AKS node

Use this runbook when an application has stopped but its kubelet mount target
remains, and the node driver that created it has been removed. If a compatible
driver is still serving, let kubelet retry `NodeUnpublishVolume`; do not replace
a working cleanup endpoint. A node that is still serving volumes on an older
client is **not stranded**. See [normal upgrade behavior](./upgrade-csi-driver.md#what-happens-to-mounts)
instead.

The procedure below was tested on **Ubuntu 24.04 (amd64)** with a **direct
mount created by v0.7.0**, Lustre `2.17.0_24_gf517bc4`, and the idle-upgrade
driver targeting `2.17.0_28_gc7c975e`. It restores just the original **node
plugin** long enough for kubelet to unpublish; it does not roll back the
release or require a manual host unmount. It has not been qualified for
staged volumes, other source releases or OS flavors, or an incompatible 1.x
layout.

## 1. Identify and isolate the affected workload

- Record the node, its original scheduling state, affected workload pod UIDs,
  exact kubelet publish targets, PVC/PV mappings and the driver version that
  created them. Keep the PVCs, PVs and backing filesystem. A loaded module
  version alone does not identify which driver created a mount.
- Coordinate with the application owner to checkpoint and stop or move the
  consumers. Cordon the affected node and pause anything that could request a
  new mount there, including pinned pods and DaemonSets. Cordon alone does
  not prevent all new mounts. A pod already terminating needs no second delete.
- Proceed only if **all** outstanding cleanup on this node belongs to the
  same known old layout. The old driver name, host socket paths, kubelet
  root, original settings, service account and permissions must still match.
  The old packages must be available for the running kernel. If you cannot
  establish this, keep the node cordoned and contact support.

## 2. Prepare the recovery pod

Use a private working directory and one Bash session. Set `CTX`, `NS`,
`NODE`, `CURRENT_DS` (the current Noble DaemonSet name), `RELEASE` (the old
Helm release name), and `OLD_VALUES` (the absolute path to the saved values).
Use an empty values file only if you know the defaults were used. Set `FILTER`
to the absolute path of the [v0.7.0 Noble renderer](./examples/render-v070-noble-recovery.jq).
The example assumes the default CSI identity and no custom entrypoint. For a
different installation use only a recovery procedure qualified for it.

```bash
set -euo pipefail
: "${CTX:?}" "${NS:?}" "${NODE:?}" "${CURRENT_DS:?}" "${RELEASE:?}" "${OLD_VALUES:?}" "${FILTER:?}"
k() { kubectl --context "$CTX" "$@"; }
DRIVER=azurelustre.csi.azure.com
KEY=azurelustre.csi.azure.com/recovery
HOLD="recovery-$(date -u +%s)"
REC="amlfs-$HOLD"
HOST=$(k get node "$NODE" -o json | jq -er --arg key "$KEY" '
  select(.status.nodeInfo.architecture == "amd64" and
    .metadata.labels["kubernetes.azure.com/os-sku-effective"] == "Ubuntu2404" and
    all(.spec.taints[]?; .key != $key)) | .metadata.labels["kubernetes.io/hostname"]')
KVER=$(k version -o json | jq -er '.serverVersion.gitVersion | ltrimstr("v")')
helm pull oci://mcr.microsoft.com/microsoft.azuremanagedlustre/azurelustre-csi-driver \
  --version 0.7.0 2>&1 | tee chart-pull.log
grep -Fx 'Digest: sha256:fd8445f43f5dc18011d833c4d862ffd8f35617f5c4b950209655434aeb9a752b' chart-pull.log
helm template "$RELEASE" ./azurelustre-csi-driver-0.7.0.tgz -n "$NS" \
  --kube-version "$KVER" -f "$OLD_VALUES" --show-only templates/node-daemonset-noble.yaml |
  k create --dry-run=client -n "$NS" -f - -o json |
  jq -e --arg host "$HOST" --arg ns "$NS" --arg pod "$REC" --arg hold "$HOLD" \
    -f "$FILTER" > recovery-pod.json
k create --dry-run=server -f recovery-pod.json -o name
```

Inspect the manifest before continuing. Its driver name and package settings
must match the mount you identified in step 1. It must create **one pod** on the
intended worker using the original CSI name and endpoint, not a second
installation. The renderer pins both plugin containers to the tested image
digest. It does not create RBAC, controller or storage objects. If admission
rejects the pod, do not disable policy. Keep `HOLD` and `REC` for the whole
recovery, including after an interruption.

## 3. Give the old node plugin exclusive use of the socket

Confirm that the taint key is unused, that the normal DaemonSet does **not**
tolerate the proposed taint (including wildcard tolerations), and that no
other installation manages the socket. Pause competing deployment changes.
Use `NoSchedule`, **not** `NoExecute`; the aim is to prevent a replacement CSI
pod without evicting other pods.

```bash
k -n "$NS" get ds "$CURRENT_DS" -o json | jq -e --arg key "$KEY" --arg hold "$HOLD" '
  def matches_hold:
    ((.effect // "") == "" or .effect == "NoSchedule") and
    (if .operator == "Exists" then ((.key // "") == "" or .key == $key)
     else .key == $key and .value == $hold end);
  all(.spec.template.spec.tolerations[]?; matches_hold | not)'
k cordon "$NODE"
k taint node "$NODE" "$KEY=$HOLD:NoSchedule"
k -n "$NS" get pods --field-selector "spec.nodeName=$NODE" -o wide
```

If a **non-serving or incompatible** node pod is still present, set
`AFFECTED_CSI_POD` to its name. Delete only that pod with normal grace, after
checking its node and DaemonSet owner. Skip this block if it is already gone.

```bash
DS_UID=$(k -n "$NS" get ds "$CURRENT_DS" -o jsonpath='{.metadata.uid}')
POD_UID=$(k -n "$NS" get pod "$AFFECTED_CSI_POD" -o json |
  jq -er --arg n "$NODE" --arg d "$DS_UID" \
    'select(.spec.nodeName==$n and any(.metadata.ownerReferences[]?; .uid==$d and .controller==true)) | .metadata.uid')
jq -n --arg uid "$POD_UID" '{apiVersion:"v1",kind:"DeleteOptions",preconditions:{uid:$uid}}' |
  k delete --raw "/api/v1/namespaces/$NS/pods/$AFFECTED_CSI_POD" -f - >/dev/null
k -n "$NS" wait --for=delete "pod/$AFFECTED_CSI_POD" --timeout=3m
```

Before creating the recovery pod, verify **both** that no competing node
plugin remains on this worker and that its registration is gone. An API
error is not proof of absence. Do not proceed until these checks succeed:

```bash
k -n "$NS" get pods -l app=csi-azurelustre-node --field-selector "spec.nodeName=$NODE" -o json |
  jq -e '.items | length == 0'
k get csinode "$NODE" -o json | jq -e --arg d "$DRIVER" 'all(.spec.drivers[]?; .name != $d)'
k create -f recovery-pod.json
k -n "$NS" wait --for=condition=Ready "pod/$REC" --timeout=7m
k get csinode "$NODE" -o json | jq -e --arg d "$DRIVER" 'any(.spec.drivers[]?; .name == $d)'
```

## 4. Verify unpublish, then restore the normal driver

The recovery pod runs the full old node plugin; **keep new workloads off
this node**. The legacy plugin cannot record which driver created a new
mount. Let kubelet retry the original unpublish. For **each** affected
target, find a successful unpublish in the recovery driver's logs and verify
the target was removed. Then verify that local Lustre cleanup has finished:

```bash
: "${PUBLISH_TARGET:?Set to the exact absolute kubelet publish target recorded for the affected pod UID}"
k -n "$NS" logs "$REC" -c azurelustre |
  grep -F 'NodeUnpublishVolume: unmount volume' | grep -F -- "$PUBLISH_TARGET " | grep -F 'successfully'
k -n "$NS" exec "$REC" -c azurelustre -- test ! -e "$PUBLISH_TARGET"
k -n "$NS" exec "$REC" -c lustre-loader -- sh -ec \
  'test "$(cat /sys/module/lustre/refcnt)" = 0 && devices=$(timeout 5 lctl dl) && test -z "$devices"'
```

Only after all checks pass, remove the recovery pod. Wait for deregistration,
then remove only the taint added above. Leave the node cordoned.

```bash
k -n "$NS" delete pod "$REC" --wait=true --timeout=3m
k get csinode "$NODE" -o json | jq -e --arg d "$DRIVER" 'all(.spec.drivers[]?; .name != $d)'
k get node "$NODE" -o json | jq -e --arg key "$KEY" --arg v "$HOLD" \
  'any(.spec.taints[]?; .key == $key and .value == $v and .effect == "NoSchedule")'
k taint node "$NODE" "$KEY:NoSchedule-"
k -n "$NS" get pods -l app=csi-azurelustre-node --field-selector "spec.nodeName=$NODE" -o wide
```

Wait for the normal node pod on **this worker** to be Ready and registered
under the original CSI name. Verify the [loaded client matches the target](./csi-debug.md#check-loaded-client-versions).
Use a fresh pod pinned to this worker to write to a test volume or scratch
directory, and read the data from another mount. While cordoned, the test
pod needs a `node.kubernetes.io/unschedulable:NoSchedule` toleration. Uncordon
only if the node was originally schedulable and the checks pass; then resume
the workload.

**If cleanup does not complete**, leave the node cordoned and contact support
with the pod/PV identities, exact target paths, versions, events and node
driver logs. Do not force-delete pods, remove PVs/PVCs or finalizers, manually
unload the module, or use a debug pod to force-unmount or erase kubelet paths.
