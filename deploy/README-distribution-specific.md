# Distribution-Specific Azure Lustre CSI Node Deployments

## Overview

This directory contains distribution-specific DaemonSet deployments for the Azure Lustre CSI driver. Each deployment targets a specific OS version to ensure proper Lustre client compatibility.

## Files

- `csi-azurelustre-node-jammy.yaml` - Ubuntu 22.04 (Jammy) nodes
- `csi-azurelustre-node-noble.yaml` - Ubuntu 24.04 (Noble) nodes
- `csi-azurelustre-node-azurelinux3.yaml` - Azure Linux 3 nodes

## Distribution Targeting

Each deployment uses:

1. **Node Targeting**: Uses node affinity and selectors to match correct node OS flavors
2. **Container Image**: Version-specific image tags like `v0.7.0-jammy`, `v0.7.0-noble`, `v0.7.0-azurelinux3`
3. **Unique Names**: Each DaemonSet has a unique name (`csi-azurelustre-node-jammy`) to prevent conflicts

## Installation

The `install-driver.sh` script deploys all necessary components:

```bash
./install-driver.sh
```

This will:

- Deploy the controller (distribution-agnostic) and the OS-specific node DaemonSets
- Each DaemonSet will only start pods on nodes with matching OS versions

## Node Pool Requirements

Your AKS cluster nodes must have the `kubernetes.azure.com/os-sku-effective` label set to one of:

- `Ubuntu2204`
- `Ubuntu2404`
- `AzureLinux3`

AKS automatically sets this label based on the node pool's OS configuration.

## Image Tags

Container images follow the pattern:

- `mcr.microsoft.com/oss/v2/kubernetes-csi/azurelustre-csi:v0.7.0-jammy`
- `mcr.microsoft.com/oss/v2/kubernetes-csi/azurelustre-csi:v0.7.0-noble`
- `mcr.microsoft.com/oss/v2/kubernetes-csi/azurelustre-csi:v0.7.0-azurelinux3`

Ubuntu images install Lustre packages with `apt-get`; Azure Linux 3 uses `tdnf`.
The image selects the target client build for that OS. The build **running in
the node's kernel** can be older: on a compatible upgrade, workloads can keep
using it until the [node becomes idle](../docs/upgrade-csi-driver.md#what-happens-to-mounts).

## Node pod containers

Every node pod (all three flavors) runs the same four-container layout, and the
same per-flavor image is reused across the first two — the behavior is selected
at runtime via the `AZURELUSTRE_CSI_ROLE` environment variable:

1. **`lustre-loader`** — a native sidecar (an init container with
   `restartPolicy: Always`, `AZURELUSTRE_CSI_ROLE=loader`). Prepares the client
   packages, manages the node's kernel modules and LNet, and checks that the
   driver can safely serve the node's mounts before the other containers
   start. A healthy compatible client can pass this check while the loader
   retries an unavailable replacement kernel package.
2. **`azurelustre`** — the CSI driver (`AZURELUSTRE_CSI_ROLE=driver`). Installs
   only the kernel-agnostic userspace tools, then serves the CSI gRPC socket.
3. **`liveness-probe`** and **`node-driver-registrar`** — the standard
   kubernetes-csi sidecars.

## Troubleshooting

To verify a client fix, [check the loaded build on each expected worker](../docs/csi-debug.md#check-loaded-client-versions).
To identify **OS flavors**, not Lustre client versions:

```bash
kubectl get nodes -o custom-columns=NAME:.metadata.name,OS-SKU:.metadata.labels.'kubernetes\.azure\.com/os-sku-effective'
```

To check DaemonSet pod distribution:

```bash
kubectl get pods -n kube-system -l app=csi-azurelustre-node,flavor=jammy -o wide
kubectl get pods -n kube-system -l app=csi-azurelustre-node,flavor=noble -o wide
kubectl get pods -n kube-system -l app=csi-azurelustre-node,flavor=azurelinux3 -o wide
```
