# Input: one trusted v0.7.0 Ubuntu 24.04 node DaemonSet rendered with its
# original settings. Output: a single recovery Pod, not a second installation.
. as $ds
| .spec.template.spec as $s
| if (.kind != "DaemonSet" or .metadata.labels.flavor != "noble" or
      $host == "" or $ns == "" or $pod == "" or $hold == "" or
      $s.nodeName != null or
      ([$s.initContainers[] | select(.name == "lustre-loader")] | length) != 1 or
      ([$s.containers[] | select(.name == "azurelustre")] | length) != 1 or
      ([$s.containers[] | select(.name == "node-driver-registrar")] | length) != 1 or
      $s.serviceAccountName == null or
      ($ds.spec.selector.matchLabels.app != "csi-azurelustre-node") or
      (($ds.spec.selector.matchExpressions // []) | length) != 0 or
      $ds.spec.template.metadata.labels.flavor != "noble" or
      ([$s.initContainers[], $s.containers[] | select(.name == "lustre-loader" or .name == "azurelustre") | .image] |
        all(. == "mcr.microsoft.com/oss/v2/kubernetes-csi/azurelustre-csi:v0.7.0-noble") | not))
  then error("Expected the released v0.7.0 Noble node template, original service account, and a single named worker")
  else {
    apiVersion: "v1", kind: "Pod",
    metadata: {
      name: $pod, namespace: $ns,
      labels: {app: "azurelustre-node-recovery", flavor: "noble", "azurelustre.csi.azure.com/recovery-run": $hold}
    },
    spec: ($s
      | .nodeSelector = ((.nodeSelector // {}) + {"kubernetes.io/hostname": $host})
      | .tolerations = ((.tolerations // []) + [
          {key:"azurelustre.csi.azure.com/recovery",operator:"Equal",value:$hold,effect:"NoSchedule"},
          {key:"node.kubernetes.io/unschedulable",operator:"Exists",effect:"NoSchedule"}
        ])
      | (.initContainers[] | select(.name=="lustre-loader") | .image) = "mcr.microsoft.com/oss/v2/kubernetes-csi/azurelustre-csi@sha256:4975f69aa09624f29b3fa5b6f3ed91b0979b21a718ca21ae300071c6c87767d1"
      | (.containers[] | select(.name=="azurelustre") | .image) = "mcr.microsoft.com/oss/v2/kubernetes-csi/azurelustre-csi@sha256:4975f69aa09624f29b3fa5b6f3ed91b0979b21a718ca21ae300071c6c87767d1"
    )
  } end
