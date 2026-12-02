# Azure azurelustre Storage CSI driver development guide

&nbsp;

## Clone repo and build locally

&nbsp;

- Clone repo

```sh
mkdir -p $GOPATH/src/sigs.k8s.io
git clone https://github.com/kubernetes-sigs/azurelustre-csi-driver $GOPATH/src/sigs.k8s.io/azurelustre-csi-driver
```

&nbsp;

- Build azurelustre Storage CSI driver

```sh
cd $GOPATH/src/sigs.k8s.io/azurelustre-csi-driver
make azurelustre
```

&nbsp;

- Run verification before sending PR

```sh
make verify
```

Verification tools are pinned and installed under
`_output/tools/<tool>/<version>` in the repository, not into system directories.
Keep this directory between local runs to reuse the installations. Release
downloads are checked against pinned SHA-256 checksums before installation.
A Go compiler meeting the minimum in [go.mod](../go.mod), Python 3.8 or later
available as `python3`, and Node.js 20 or later remain prerequisites.
Installing uncached Python tools requires pip, and installing
uncached markdownlint requires npm. Python-based verifiers use the shared
[Python prerequisite check](../hack/ensure-python.sh) to report how to install
or activate a missing prerequisite. Verification does not create or modify the system
`python` command. The [Linux workflow](../.github/workflows/linux.yaml) selects
Python 3.12 explicitly; fresh CI runners install the pinned verification tools.

The module's `go` directive declares the minimum version; it does not select the
latest compiler patch. CI uses [ci-go-version.sh](../hack/ci-go-version.sh) to
derive the matching release series (for example, `1.26.x`) and installs its latest
available patch with `actions/setup-go`. There is no `toolchain` directive to
update for each patch release.

For local verification, use an up-to-date patch in the same release series.
A newer host Go may exceed the pinned golangci-lint binary's supported version;
select a compatible installed compiler or set `GOTOOLCHAIN` to a specific patched
version in that series. Automatic toolchain selection does not downgrade a newer
Go or continually update an already-compatible compiler.

Package builds select their compiler independently. Microsoft Go/SystemCrypto
builds should retain `GOTOOLCHAIN=local` rather than downloading an upstream
toolchain. Record the resolved compiler version for release builds.

For pin locations, release hashes, dependency-lock updates, and isolated
validation commands, see [Maintaining verification tools](verification-tools.md).

Go lint policy is defined in [.golangci.yaml](../.golangci.yaml). Verification
uses `modernize` for current Go idioms, `unparam` for unused parameters and
results, and `fatcontext` for nested contexts in loops and closures. Tests use
`usetesting` to prefer `t.Context()`, `t.TempDir()`, `t.Chdir()`, and `t.Setenv()`
where appropriate so resources follow the test lifetime.

Additional lint checks cover these conventions:

| Linter | Purpose |
| --- | --- |
| `canonicalheader` | Use canonical HTTP header names. |
| `dogsled` | Flag assignments that discard too many return values. |
| `dupword` | Detect accidentally repeated words in comments and strings. |
| `errname` | Give sentinel errors and error types recognizable names. |
| `exptostd` | Prefer standard-library equivalents of experimental APIs. |
| `forbidigo` | Use klog and return errors; only main may terminate the process. |
| `goconst` | Detect repeated production strings; preserve literal test fixtures. |
| `gocritic` | Check suspicious constructs with its default stable rules. |
| `godoclint` | Keep Go documentation consistent with the symbols it describes. |
| `goprintffuncname` | Name printf-style helpers with an f suffix. |
| `govet.deepequalerrors` | Assert error contracts instead of comparing private error fields. |
| `grouper` | Group constants while allowing separate enum and unrelated constant blocks. |
| `iface` | Detect duplicate interfaces with identical method sets. |
| `iotamixing` | Avoid mixing iota and explicit constants in one block. |
| `mirror` | Use matching string or byte APIs without unnecessary conversions. |
| `perfsprint` | Replace unnecessary formatting calls with simpler expressions. |
| `testableexamples` | Give Go examples expected output so tests execute them. |
| `testifylint` | Enable all checks for assertions and suite helpers. |
| `thelper` | Mark test helpers so failures point to their callers. |
| `tparallel` | Check parallel subtest scheduling and cleanup consistency. |

General Go checks remain enabled to catch mistakes when a construct is first
introduced, even when the current code has no examples, parallel tests, or iota
declarations. SQL, span-lifecycle, and zerolog checks are not enabled because the
driver does not use those APIs directly; add their checks with the APIs if needed.

The blocking `RunGRPCServer(ctx, ...)` API owns endpoint setup, serving, and
shutdown. `Driver.Run(ctx, endpoint)` returns lifecycle errors to the executable;
completed cancellation-driven shutdown returns `nil`.
Driver and test-client constructors return errors to their callers rather than
terminating the process. Canonical unit tests include the Azure client helper's
synthetic constructor tests; they do not authenticate or contact Azure.
The Azure test helper uses Track 2 cloud configuration for both credentials and
ARM requests. Public, China and US Government cloud names and aliases are
case-insensitive; unknown names fail instead of silently selecting the public
cloud. The retired `AzureGermanCloud` is rejected; current German regions use
`AzurePublicCloud`.
Test resource-group cleanup returns lookup, deletion and polling errors to the
caller instead of hiding teardown failures. A confirmed missing group is a
successful no-op; a polling timeout does not establish that deletion completed.

&nbsp;

### Volume statistics

Use the published Kubernetes modules rather than importing `k8s.io/kubernetes`.
The driver implements `NodeGetVolumeStats` with `golang.org/x/sys/unix.Statfs`,
returning filesystem byte and inode counters through CSI. These are the mounted
filesystem's counters, not a directory traversal or per-PVC quota measurement.
Keep used space based on free blocks, not blocks available to users, so reserved
blocks are not counted as used.

### Kubernetes dependencies

[Module verification](../hack/verify-gomod.sh), run by `make verify`, rejects
`k8s.io/kubernetes` anywhere in the resolved dependency graph, including
transitive dependencies and replacement targets. Other replacement directives
are not prohibited.

Use ordinary `go get` commands for dependency updates, followed by
`go mod tidy` and `go mod vendor`. Keep Kubernetes release-family versions
compatible with the Azure cloud-provider modules and review Go/tool requirements.
Then run `make verify` and `make sanity-test-local`.

The driver reuses the Azure cloud-provider configuration, cache and operation
metrics packages, but does not instantiate the full cloud provider. Keep
`sigs.k8s.io/cloud-provider-azure/pkg/provider` out of production and test imports:
its cloud-controller implementation brings unrelated VM, load-balancer and route
clients into the build. Driver authentication and ARM clients are constructed
directly through the Azure SDK. The root cloud-provider module remains required
for the reused packages, so its dependency and Go-version requirements still apply.

#### Status-controller leader election

The node-status controller uses two replicas with active/standby coordination.
Both replicas must not independently reconcile and garbage-collect the same
status objects during normal operation. Fresh decisions matter particularly
when optional mount admission is enforced: stale decisions can deny new mounts.
The provisioner's election selects a different service and cannot substitute
for this controller's own Lease.

[node_status_service.go](../pkg/azurelustre/node_status_service.go) reuses the
existing `client-go` dependency for Lease acquisition, renewal, retry, leadership
callbacks, and the election health watchdog. This avoids owning a custom
distributed renewal protocol. A single replica would remove the election
requirement but give up the selected standby/failover behavior.

The dependency surface is larger than that call site. At the pinned version,
[leasecandidate.go](../vendor/k8s.io/client-go/tools/leaderelection/leasecandidate.go)
is part of the same Go package and imports the umbrella
[informer factory](../vendor/k8s.io/client-go/informers/factory.go). That generated
factory imports resource-specific informers and listers across Kubernetes API
groups. Go resolves imports for the package, not just the functions a caller
uses, so ordinary Lease election also expands the vendored package closure.
Informers watch/cache API objects; listers provide typed access to those caches.

The status controller does not instantiate that factory, call `NewCandidate`,
or enable Kubernetes coordinated leader election. Vendoring those packages
does not start a fleet of watches, require `LeaseCandidate` permissions, or
grant API access. Actual resource access remains controlled by the shipped
RBAC and the controller's explicit calls.

More packages still mean build, dependency-scanning, and maintenance work.
Linker elimination of unreachable code does not establish zero binary or
memory overhead; file counts are not measurements of those costs. Review
upstream API compatibility and security fixes when updating dependencies.
Keep the vendor tree reproducible with `go mod vendor`; trimming upstream
files by hand would introduce a locally maintained fork.

The [elector](../vendor/k8s.io/client-go/tools/leaderelection/leaderelection.go)
does not guarantee fencing against every possible overlapping leader. We still
own reconciliation cancellation, scoped permissions, health checks, and safe
write behavior. The controller does not release the Lease early on shutdown,
so a successor waits for expiry rather than immediately overlapping potentially
in-flight writes. Election alone must not authorize disruptive client changes.
For namespace ownership, migration, and failover behavior, see
[status-controller availability and permissions](../charts/README.md#status-controller-availability-and-permissions).

#### Automated dependency updates

[Dependabot](../.github/dependabot.yml) opens routine Go version updates against
`development`, with at most ten open PRs. Azure SDK and CSI minor/patch updates
remain grouped by family; other dependencies receive individual PRs.

The Azure cloud provider and its submodules have a separate patch-only group.
Minor and major version updates are explicitly ignored, including minor updates
of the `v0` client modules, because their shared Azure SDK types can change.
Kubernetes updates and larger provider-family updates require deliberate version
selection and compatibility verification.

Patch-only updates are not guaranteed compatible and do not impose a Go-version
ceiling. CI still checks every candidate. This policy does not change the GitHub
Actions configuration or security-update behavior; the non-default target branch
scopes these settings to routine version updates.

### Ubuntu mirror startup tests

`go test ./pkg/azurelustreplugin -run '^TestMirrorSelectionHTTP$'` uses real
curl on loopback to check range responses and skipping a previously failed
mirror. [verify-ubuntu-mirror-budget.sh](../hack/verify-ubuntu-mirror-budget.sh)
tests the acquisition deadlines directly in Bash as part of `make verify`.
The Linux probe test uses `/bin/bash` and looks for curl and GNU `timeout` in
`/usr/bin` and `/bin`. Neither check needs Docker, APT, or a public mirror.

After `make container`, run `make test-ubuntu-mirror-images` (also run by Linux
CI). With networking disabled, the check uses `apt-get --print-uris update` to
verify the Ubuntu and third-party source URLs. It also runs `--download` with
real APT and no remote indexes: a one-time update failure must switch mirrors
and recover with two already-installed packages. A missing second package must
trigger a retry on the alternate and fail when the budget expires. Neither
case downloads or installs a `.deb`.
See [Ubuntu startup diagnostics](csi-debug.md#slow-ubuntu-package-downloads-during-startup)
for the selection and retry policy.

### Verify Helm chart source changes

The repository stores one unpackaged chart source at
`charts/latest/azurelustre-csi-driver`. Keep its `Chart.yaml` version at
`0.0.0`, its `appVersion` at `latest`, and `values.yaml` `image.tag` at
`latest`. Run `make verify` after changing templates or values.

Do not commit chart archives, an index, or versioned chart directories. The
clients Ev2 release pipeline clones a reviewed commit, applies release metadata
to a temporary copy, and publishes the released chart to MCR as an OCI
artifact.

The Helm chart version and CSI driver version are independent. Ev2 receives a
bare chart/extension version such as `A.B.C` and a separate driver image family
such as `vX.Y.Z`. It writes `A.B.C` to the chart `version`, and writes `vX.Y.Z`
to `appVersion` and `image.tag`. `appVersion` is informational; `image.tag`
selects the actual flavored images. Never derive either input from the other.

### Build container image locally for testing

Set up a personal ACR if you don't have one (one-time):

```sh
az group create --name <alias>-csi-infra --location <region> --subscription <subscription>
az acr create --name <alias>csiacr --resource-group <alias>-csi-infra --sku Basic --tags owner=<alias>
```

Log in before pushing:

```sh
az acr login --name <alias>csiacr
```

Build and push images:

```sh
REGISTRY="<alias>csiacr.azurecr.io" make build-push-latest
```

This pushes flavor-suffixed tags (e.g., `latest-jammy`, `latest-noble`), not just an
unsuffixed `:latest`.

To build for ARM64 (noble only — jammy doesn't support ARM64):

```sh
sudo apt install gcc-aarch64-linux-gnu                         # one-time: install cross-compiler
docker run --privileged --rm tonistiigi/binfmt --install arm64 # one-time: enable arm64 emulation for Docker
REGISTRY="<alias>csiacr.azurecr.io" make build-push-latest ARCH=arm64
```

> **Note:** The `azurelustre-csi-integration` repository on team ACRs (e.g.,
> `tip5csiacr`) is reserved for CI builds. Don't push to it manually.

Optionally, set up a purge task to avoid storage costs from old images:

```sh
az acr task create --name purge-old-images \
    --registry <alias>csiacr --resource-group <alias>-csi-infra \
    --cmd "acr purge --filter 'azurelustre-csi:.*' --ago 30d --untagged" \
    --schedule "0 4 * * 0" --context /dev/null
```

Note: This builds images from the local Dockerfile for development and testing.
Production images are built through DALEC (see below).

#### Ubuntu build mirror

Local Docker builds use the base image's APT sources by default. To build the
driver and all amd64 images locally, using Azure's mirror for the Ubuntu images:

```sh
make container UBUNTU_BUILD_MIRROR=http://azure.archive.ubuntu.com/ubuntu/
```

For a single Ubuntu image, run `make quicklustre` first, then pass the same
setting to `make docker-build-jammy` or `make docker-build-noble`.

Supply a repository URL that serves the base, updates, backports, and security suites for the target
architecture. For Noble on ARM64, use `http://azure.ports.ubuntu.com/ubuntu-ports/`
to select Azure. Do not include credentials in a Docker build argument.
The build uses the specified mirror without probing or switching. The finished
image retains its original APT sources, and node startup still selects its own
mirrors. Azure Linux and production DALEC builds are unaffected.

&nbsp;

## DALEC image builds

Production images are built through [DALEC](https://github.com/Azure/dalec-build-defs),
not from the Dockerfiles in this repo. The Dockerfiles
(`pkg/azurelustreplugin/Dockerfile`) are only for local development and testing;
released images come from generated DALEC specs under
`specs/kubernetes-csi-azurelustre/` in the dalec-build-defs repo. The project has
separate templates for Azure Linux 3, Ubuntu Jammy, and Ubuntu Noble, with a
`matrix.yml` that controls generation. Each generated spec pins the commit for
an upstream CSI tag and builds with `make azurelustre-dalec`.

Stable and prerelease tags trigger separate generated-spec PRs. For example,
`v0.7.0-rc.1` is represented as `0.7.0~rc.1` in the DALEC spec and produces
images tagged `v0.7.0-rc.1-<flavor>`. Generated-spec PRs require human review.
The project also opts into Go module vulnerability scanning; its CVE remediation
PRs require human review as well.

For local iteration, build and run the image from the Dockerfile with
`make container`. The DALEC images are produced during the release process — see
[RELEASE.md](../RELEASE.md) for the full release and tagging flow.

&nbsp;
&nbsp;

## Test locally using csc tool

&nbsp;

- Install CSC

Install `csc` tool according to <https://github.com/rexray/gocsi/tree/master/csc>:

```console
mkdir -p $GOPATH/src/github.com
cd $GOPATH/src/github.com
git clone https://github.com/rexray/gocsi.git
cd rexray/gocsi/csc
make build
```

&nbsp;

- Setup variables

```sh
readonly volname="testvolume-$(date +%s)"
readonly cap="MULTI_NODE_MULTI_WRITER,mount,,,"
readonly target_path="/tmp/lustre-pv"
readonly endpoint="tcp://127.0.0.1:10000"

readonly lustre_fs_name=""
readonly lustre_fs_ip=""
```

&nbsp;

- Start CSI driver locally

```console
cd $GOPATH/src/sigs.k8s.io/azurelustre-csi-driver
./_output/azurelustreplugin --endpoint $endpoint --nodeid CSINode -v=5 &
```

> Before running CSI driver, create "/etc/kubernetes/azure.json" file under testing server(it's better copy `azure.json` file from a k8s cluster with service principle configured correctly) and set `AZURE_CREDENTIAL_FILE` as following:

```console
export AZURE_CREDENTIAL_FILE=/etc/kubernetes/azure.json
```

&nbsp;

### 1. Get plugin info

```console
csc identity plugin-info --endpoint $endpoint
```

&nbsp;

#### 2. Create an azurelustre volume

```console
csc controller new --endpoint $endpoint --cap $cap --req-bytes 2147483648 --params "fs-name=$lustre_fs_name,mgs-ip-address=$lustre_fs_ip" $volname
```

&nbsp;

#### 3. Publish volume

```console
mkdir /tmp/target-path
volumeid=$(csc node publish --endpoint $endpoint --cap $cap --target-path $target_path --vol-context "fs-name=$lustre_fs_name,mgs-ip-address=$lustre_fs_ip" $volname)
```

&nbsp;

#### 4. Unpublish volume

```console
csc node unpublish --endpoint $endpoint --target-path $target_path $volname
```

&nbsp;

#### 5. Delete azurelustre volume

```console
csc controller del --endpoint $endpoint volumeid
```

&nbsp;

#### 6. Validate volume capabilities

```console
csc controller validate-volume-capabilities --endpoint $endpoint --cap $cap volumeid
```

&nbsp;

#### 7. Get NodeID

```console
csc node get-info --endpoint $endpoint
```
