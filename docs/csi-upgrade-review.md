# Reviewing safe CSI and Lustre client upgrades

## Current review snapshot

The implementation and evidence snapshot below is
[`15d37bf7`](https://github.com/jeffbearer/azurelustre-csi-driver/commit/15d37bf704d22438a70a636ca105a1ce47dce7da),
published December 1, 2026. File counts describe that revision; use the PR's
**Files changed** view for the live comparison.

| Where to review | Comparison | Purpose |
| --- | --- | --- |
| [Implementation review #398](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files) | 81 non-vendor files against the vendor-only base | Primary code-review surface; review-only draft, not a merge target |
| [Combined PR #382](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/382) | 509 files against `development`, including 428 vendor files | Normal CI and eventual landing |

Both PRs use the same feature branch. The
[vendor-only base](https://github.com/kubernetes-sigs/azurelustre-csi-driver/tree/a438c7add9442733b54af182a5bd7f813fa8c4ad)
is a temporary review scaffold, not an independently landable change: module
verification removes unused packages until the consuming imports are present.
Do not merge the review PR or the vendor base separately. Approvals on #398 do
not automatically transfer to #382.

## Start here: the customer outcome

Updating a CSI container must not tear down the host kernel runtime that is
serving application I/O. Conversely, installing a newer container or package does
not prove that a newer Lustre kernel module is running.

This design separates **driver delivery** from **client activation**:

| Operation | What changes | What must remain safe |
| --- | --- | --- |
| Compatible CSI driver rollout | Node plugin, loader, and userspace containers | Existing application mounts and I/O continue using the resident host runtime |
| Coordinated client activation | Installed client packages and loaded kernel modules | No workload eviction or forced unmount; switch only after visible Lustre mounts have gone |
| Explicit template staging | Desired DaemonSet template, with `OnDelete` | Existing node Pods keep their revision; adoption is deliberately deferred |
| Guarded driver teardown | Driver resources after volume cleanup | Stop new activation grants; refuse removal while reservations or Node ownership remain |
| Approved node maintenance | Node image, kernel, or failed runtime | Separate workload/disruption procedure; verify the actual runtime afterward |

Preserving application I/O, rather than preserving the identity of every CSI
Pod, lets compatible driver fixes reach existing nodes. Verifying the resident
runtime, rather than requiring a reboot, allows client adoption when workloads
finish naturally. Neither choice makes a permanently mounted workload disappear.

**Review scope:** approve the implementation and its safety contract separately
from an extension release. The native evidence below does not qualify the
extension platform's manual/automatic upgrade or release rollback.

## Two reading paths

### Full implementation: six bounded passes

Read the canonical implementation and its paired tests before the deployment
mirrors. The [file map](#file-map) is the complete inventory, not a requirement to
review all 81 files in alphabetical order.

| Pass | Read first | Question to settle |
| --- | --- | --- |
| 1. Service continuity | [Startup contract](#host-runtime-preservation-and-startup), [entrypoint.sh](../pkg/azurelustreplugin/entrypoint.sh), [node_startup.go](../pkg/azurelustre/node_startup.go), [nodeserver.go](../pkg/azurelustre/nodeserver.go) | Can existing I/O and cleanup continue while unsafe new mounts remain blocked? |
| 2. Facts and authority | [Ownership model](#facts-and-authority), [node_fact_reporter.go](../pkg/azurelustre/node_fact_reporter.go), [node_status_service.go](../pkg/azurelustre/node_status_service.go), [node_status_controller.go](../pkg/azurelustre/node_status_controller.go) | Are observed runtime, identity, freshness and controller authority kept distinct? |
| 3. Activation coordination | [State flow](#coordinated-activation), [node_activation_budget.go](../pkg/azurelustre/node_activation_budget.go), [node_activation_controller.go](../pkg/azurelustre/node_activation_controller.go), [node_activation.go](../pkg/azurelustre/node_activation.go) | Can a race, failover or uncertain write lose a reservation, cordon ownership or new-mount exclusion? |
| 4. Loader and recovery | [client_activation_loader.go](../pkg/azurelustre/client_activation_loader.go), its [tests](../pkg/azurelustre/client_activation_loader_test.go), and [startupState.sh](../pkg/azurelustreplugin/startupState.sh) | Does offline switching or interrupted bootstrap resume only owned, currently authorized work? |
| 5. Teardown | [Teardown contract](#guarded-teardown), [predelete.go](../pkg/azurelustre/predelete.go), its [tests](../pkg/azurelustre/predelete_test.go), and [uninstall-driver.sh](../deploy/uninstall-driver.sh) | What prevents uninstall from deleting the ledger while activation obligations survive? |
| 6. Delivery and evidence | [Helm delivery](#helm-delivery), then [direct-manifest parity](#direct-manifest-and-script-parity), [evidence](#evidence-and-remaining-gates) and [approval questions](#decisions-requested-from-reviewers) | Do both installation paths preserve the same contract, and which claims are actually qualified? |

### Incremental reading after the host-runtime foundation

These are logical implementation increments, not independently landable PRs.
The first four led to the native-tested candidate; the fifth adds the later
teardown interlock and has separate local/CI evidence.

| Commit | Need | Primary reading |
| --- | --- | --- |
| [`fa2929aa`](https://github.com/jeffbearer/azurelustre-csi-driver/commit/fa2929aa300641d513d04eecd5932b085f9b883c) | Do not begin a disruptive switch while package retrieval can still fail | Offline preparation in [entrypoint.sh](../pkg/azurelustreplugin/entrypoint.sh) and the [native package verifier](../test/deploy/verify-native-client-packages.sh) |
| [`c6f70319`](https://github.com/jeffbearer/azurelustre-csi-driver/commit/c6f703196601da43f53fa9b59c5e5bc0baf7613a) | Multiple flavors or controller failover must not oversubscribe activation | [Reservation and fencing](../pkg/azurelustre/node_activation_budget.go) and [race tests](../pkg/azurelustre/node_activation_budget_test.go) |
| [`e58aca7a`](https://github.com/jeffbearer/azurelustre-csi-driver/commit/e58aca7a423956c823bb5bce4e97da6f82f2e7c5) | Join preparation, natural workload completion, authorization, switching, and recovery | [Cluster controller](../pkg/azurelustre/node_activation_controller.go), [node broker](../pkg/azurelustre/node_activation.go), and [loader](../pkg/azurelustre/client_activation_loader.go) |
| [`daf6c98c`](https://github.com/jeffbearer/azurelustre-csi-driver/commit/daf6c98c471a9041f3107110efa08a03ec06f013) | A loader restart after inserting only part of the initial stack must recover safely | Bootstrap intent and artifact checks in [loader code and tests](../pkg/azurelustre/client_activation_loader_test.go), plus [startup-state helpers](../pkg/azurelustreplugin/startupState.sh) |
| [`15d37bf7`](https://github.com/jeffbearer/azurelustre-csi-driver/commit/15d37bf704d22438a70a636ca105a1ce47dce7da) | Uninstall must not discard live activation ownership | [Typed teardown guard](../pkg/azurelustre/predelete.go), shared-Lease pause, both uninstall paths, retained scoped permissions and guard-only cordon toleration |

The recovery merge is `89cc685c`. The historical `89cc685c..daf6c98c`
comparison covers only the first four increments: 40 non-vendor files, 4,232
additions and 37 deletions. It is not the current review scope. Use #398 for the
complete implementation without vendor material, or inspect the linked teardown
commit for that later increment. Keep recovered upstream changes and review-only
branch topology distinct from authored runtime changes.

## Host-runtime preservation and startup

The loader's normal termination path preserves Lustre/LNet, whether the node is
busy or idle. Zero module reference counts and a container shutdown signal do
not authorize a host-runtime replacement.

Cleanup-capable startup opens the CSI endpoint while package setup recovers.
Ordinary unmounts and already-published idempotent retries remain available.
**New `NodePublishVolume` mounts** require working driver utilities, healthy
runtime observations, and a policy-supported resident client. This is not a new
`NodeStageVolume` gate. Optional image-admission enforcement adds its own checks;
turning that optional feature off does not disable the startup runtime check.

The driver retries failed userspace setup without restarting the endpoint.
Liveness, loader readiness, new-mount readiness, and rollout completion therefore
answer different questions. A live CSI service is not proof that new mounts are
safe; a restarting loader is not proof that a healthy resident runtime is lost.

### Why not simply restart the Pod?

The host kernel survives container replacement. Blind package replacement or
module unloading in the entrypoint risks disrupting running mounts and confusing
installed artifacts with the resident version. Keeping `OnDelete` as the only
delivery strategy avoids some Pod replacements but also leaves compatible driver
fixes unapplied. Default `RollingUpdate` and separately coordinated activation
address these two problems independently.

## Facts and authority

| Object or component | Responsibility | What it does not prove |
| --- | --- | --- |
| Compatibility-policy ConfigMap | Desired client, supported combinations, optional image admission, activation limits | Actual kernel state or completed adoption |
| Node-fact Lease | Driver reports runtime, Node/boot/Pod identity, image/container identity and freshness | Authority to load an arbitrary module or ignore changed policy |
| `AzureLustreNodeStatus` | Controller-derived compatibility and operational visibility | An independent source of runtime truth |
| Leader-election Lease | Selects the active status/activation reconciler | Ownership of an in-progress switch after a timeout |
| Activation-budget Lease | Node UID/request-bound reservations and teardown pause, sharing one resourceVersion boundary | Permission to discard an uncertain or failed switch |
| Node activation annotation | Correlated phase, source/target, deadline and CSI cordon ownership | A replacement for fresh runtime observations |
| Pod-private files and package cache | Intent, request/result, short-lived load permission and exact cached artifacts | A cross-Pod recovery journal or authorization from the image alone |

Facts are reported every 30 seconds and expire after 90 seconds. They bind the
actual loaded client to the current Node, boot, Pod and container identities.
New fact Leases have Node ownership; renewal preserves existing owner references
rather than silently migrating legacy objects.

Two status-controller replicas use leader election in a namespace separate from
node-fact writers. A healthy follower can be Ready without being leader. The
leader-election Lease and activation-budget Lease are intentionally distinct:
losing leadership must not forget a node that is already switching.

The node driver brokers Kubernetes authorization; the loader has no service
account credentials. The loader is still privileged and operates on the host
kernel. Identity checks and the credential split are protocol safeguards, not
isolation from a compromised host. Review the RBAC along with the Go checks.

## Coordinated activation

```mermaid
flowchart TD
    P["Policy target differs from observed client"] --> C["Prepare exact target packages and recovery cache"]
    C --> R["Reserve cluster-wide slot; record owned cordon"]
    R --> W["Waiting: workloads finish naturally"]
    W -->|deadline or changed eligibility before switching| D["Deferred: release only owned cordon; retry later"]
    W -->|no visible Lustre mounts and fresh authorization| S["Switching: persist intent; gate new mounts"]
    S --> T["Nonforced unload; offline replacement; authorized load"]
    T -->|target healthy and correlated| OK["Succeeded"]
    T -->|supported recovery client healthy and correlated| REC["Recovered"]
    T -->|unproven runtime or uncertain outcome| F["Failed: keep slot and cordon"]
    OK --> U["Release reservation and only the CSI-owned cordon"]
    REC --> U
    F --> E["Require fresh recovery evidence; do not time out ownership"]
```

Preparation is not a persisted `Preparing` phase. The protocol also defines
`Cancelled`; do not infer a separate `Recovering` phase from the diagram.
Review the actual phase handling in
[client_activation.go](../pkg/azurelustre/client_activation.go) and
[node_activation_controller.go](../pkg/azurelustre/node_activation_controller.go).

### Safety boundaries to follow in code

| Boundary | Mechanism | Failure avoided |
| --- | --- | --- |
| Before cordon | Compare-and-swap reservation, Node UID/request fencing, correlated Node update | Two leaders or OS flavors consuming the same budget; freeing a slot after an uncertain API response |
| While waiting | Cordon without eviction; keep cleanup available; wait for all visible Lustre mounts, including non-CSI and temporary mounts | Mistaking application scheduling or a CSI-only inventory for an idle host |
| Before switching | Local new-mount exclusion, fresh API/projected policy agreement, source/target and Pod identity checks; intent written before the API transition | A new mount racing module removal; losing the recovery record at the transition |
| Before loading | Driver-issued authorization expires after 10 seconds and is renewed when at most 5 seconds remain | Loading a now-withdrawn target or recovery client from an old request |
| After interruption | Correlate intent/result with runtime and identity; do not automatically release `Switching` or `Failed` reservations | Another node starting while a previous node has an unknown runtime |
| On completion | Fresh healthy supported runtime and correlated completion or new-boot evidence | Treating a package command's exit status as adoption proof; clearing someone else's cordon |

An identified but unsupported source client can be drained toward a supported
target. It is not automatically an eligible recovery client. The target and any
cached recovery client need current policy authorization.

Same-boot Pod replacement during switching is not the same as a loader-container
restart: the Pod-private journal is lost, and the controller fails closed rather
than assuming success. Recovery may require approved maintenance.

### Defaults and deliberate trade-offs

| Control | Default | Scope |
| --- | --- | --- |
| DaemonSet update strategy | `RollingUpdate`, `10%` unavailable | Per OS-flavor DaemonSet; driver delivery |
| Activation concurrency | One node | Cluster-wide, across managed flavors |
| Pre-switch wait | 1,800 seconds | One attempt before deferral, not an adoption deadline |
| Retry delay | 3,600 seconds | Deferred/recovered attempt |
| Workload-pause guidance | Every 300 seconds | User-visible explanation while waiting |
| Optional image-admission capability/enforcement | Off | Distinct from cleanup-capable startup runtime checks |

Indefinite mounts can cause repeated deferral. No-eviction safety and a guaranteed
finite adoption deadline cannot both be unconditional. An urgent fix requires an
explicitly agreed workload-pause/maintenance policy, not a hidden timeout that
forces unmounts.

### Interrupted cold bootstrap

Cold startup is different from replacing an established client. Before the
first module insertion, the loader proves the allowlisted stack is absent,
prepares packages, and records Pod/boot/target identity plus exact artifact
metadata. A container restart can then restore those cached artifacts into its
fresh container filesystem and finish the same owned bootstrap without purging
or unloading the partial resident stack.

Unknown partial stacks, foreign ownership, mismatched resident metadata and
changed artifact manifests fail closed. `srcversion` alone is not a unique
client-release identity. The private `emptyDir` survives a container restart,
not Pod replacement.

A matching `Switching` activation request takes precedence over parsing cold
bootstrap state. Otherwise, an irrelevant damaged bootstrap record could block
recovery of the higher-priority transaction already in progress.

## Guarded teardown

No remaining PVs is not sufficient proof that activation ownership has retired.
After the PV check, the typed guard adds `azurelustre.csi.azure.com/teardown` to
the installation's activation-budget Lease. Its resourceVersion compare-and-swap
serializes the pause with new reservation writes. New grants stop; existing
reservations and recovery can continue. Remaining reservations, active Node
transactions, owned cordons, malformed state or API errors block removal.

The pause survives guard/controller restarts and has no automatic expiry. Retry
does not erase ownership. If the control namespace is already absent, the guard
still checks Nodes without recreating that namespace or its ledger.

Helm and direct uninstall run the matching driver image with an explicit
activation-check flag, so an older PV-only binary cannot silently pass. Direct
`--force` skips only the PV check. The guard can tolerate a manual cordon without
changing it; a CSI-owned cordon still blocks teardown.

Only the scoped activation Role/RoleBinding are ordinary Helm resources marked
`helm.sh/resource-policy: keep`. They survive partial Helm deletion until
Kubernetes deletes the control namespace; neither the namespace nor ledger is
marked for retention. Later disabling guard/RBAC settings does not revoke the
kept pair, and retention cannot restore permissions already removed elsewhere.

**Prerequisites:** finish rolling out fixed status controllers and stop
install/upgrade automation. The guard's explicit flag rejects old guard binaries,
not old coordinators that ignore the pause. For retry and cancellation, follow
the [safe teardown procedure](../charts/README.md#safe-teardown-procedure) and
[cancellation instructions](../charts/README.md#cancel-an-interrupted-teardown).
Never clear reservations, Node ownership or cordons just to make uninstall pass.

## Evidence and remaining gates

### Current implementation checks

At `15d37bf7`, focused activation/pre-delete, CLI and deployment-guard Go tests
passed with the race detector. Local golangci-lint reported zero issues; the
native driver build, guard verifier, chart/static parity, Helm lint, ShellCheck,
Markdown/YAML and whitespace checks passed. The final guard checks include
default/empty/null/custom tolerations and retained-permission rendering.
Local execution logs are retained separately, not attached to this guide.

The following GitHub workflow runs for that head succeeded on December 1, 2026:

| Workflow run | Result |
| --- | --- |
| [Static Checks](https://github.com/kubernetes-sigs/azurelustre-csi-driver/actions/runs/46682954442) | Passed |
| [Sanity Test Local](https://github.com/kubernetes-sigs/azurelustre-csi-driver/actions/runs/46682954125) | Passed |
| [codespell](https://github.com/kubernetes-sigs/azurelustre-csi-driver/actions/runs/46682954421) | Passed |
| [Linux Tests](https://github.com/kubernetes-sigs/azurelustre-csi-driver/actions/runs/46682954385) | Passed |
| [CodeQL](https://github.com/kubernetes-sigs/azurelustre-csi-driver/actions/runs/46682954591) | Passed |
| [Trivy vulnerability scanner](https://github.com/kubernetes-sigs/azurelustre-csi-driver/actions/runs/46682954551) | Passed |

These results do not execute the live Helm/RBAC/namespace/scheduler teardown
scenarios below. They also do not qualify an extension release. The native
campaign in the next section predates the teardown repair.

### Native candidate evidence

The November 30, 2026 native campaign used candidate
`e3e742a8c1beb8f41d948a42d4c572fe3458cd77`, baseline
`95e9284c114b28329ffa9c951470b92472f30153`, and exact image digests.
It ran on Ubuntu 24.04 (`6.8.0-1073-azure`) and Azure Linux 3
(`6.6.161.1-1.azl3`), amd64. Client A was `2.17.0_24_gf517bc4`;
client B was `2.17.0_28_gc7c975e`.

Before publication, an approved email-privacy repair changed only unpublished
commit metadata and the corresponding parent IDs. Each original file tree,
commit message, author/committer name and timestamp was preserved. The as-built
identities in the receipts map to the review branch as follows:

| As-built identity in qualification receipts | Equivalent review commit | Identical Git tree |
| --- | --- | --- |
| Candidate `e3e742a8c1beb8f41d948a42d4c572fe3458cd77` | `daf6c98c471a9041f3107110efa08a03ec06f013` | `35e4ff77e6bf11fd3fbe36185d1f8abb18e5fbf7` |
| Baseline `95e9284c114b28329ffa9c951470b92472f30153` | `e58aca7a423956c823bb5bce4e97da6f82f2e7c5` | `cae24ccf8b5a79b312104c973230e348e6ef18c0` |

Use the review commits for Git comparisons. The as-built IDs remain historical
image/evidence identifiers, not commits to fetch from this branch. This mapping
does not claim that images were rebuilt or native tests rerun after the metadata
repair. The historical documentation commits `47c9a028` and `7c210a83` did not
change runtime source. The later `15d37bf7` teardown repair does: the native
campaign was not rerun for that change, and its local/CI checks above must not be
presented as live uninstall/reinstall evidence.

| Behavior | Observed result | Boundary on the claim |
| --- | --- | --- |
| Ordinary startup and post-recovery mounts | Real checksum/progress I/O on all three workers | These two OS/kernel combinations, not every supported kernel |
| Interrupted cold bootstrap on both OS flavors | Failure after LNet insertion; foreign/unowned/mismatched state rejected; exact cached restoration completed | Same Pod and boot, fresh container filesystem; not cross-Pod recovery |
| Driver baseline/candidate round trips | Baseline to candidate to baseline to candidate; existing application Pods/restart counts preserved, continuing I/O and fresh mounts | Development commits/digests, not semantic release ordering or extension rollback |
| Client A to B | All workers adopted B; loader interruption plus malformed bootstrap state recovered on one node per OS | Activation resume priority, same Pod and boot |
| Client B to A | Fresh B workload baseline, natural completion and exact A runtime afterward | Fixed candidate driver, not rollback to an older driver/schema |
| Cluster budget | Both client directions observed all workers waiting/completing, peak active nodes one | Does not by itself prove every API race or fleet topology |

The retained report contains **30 passing JUnit cases in eight suites: eight
lab preflights and 22 functional cases**. These are not 30 unique scenarios or
the Go unit-test count. Two reboots prepared empty-host fixtures; recovery and
activation required no reboots. The repository-outage fault used a refused
HTTP(S) proxy with a failed probe, not complete network isolation.

The campaign used expedited activation timing (`600/60/60` seconds). Earlier
default-timing evidence belongs to `95e9284c`, not a new default-duration run at
the candidate. Candidate version labels and baseline labels were not ordered
as releases. The lab and its registry were deleted after evidence collection;
historical digests are identifiers, not available download locations.

Build-time receipts precede native execution. Use the final native report for
runtime outcomes rather than interpreting a build receipt as a live test.

### Packaging dependency

[DALEC PR #36260](https://github.com/Azure/dalec-build-defs/pull/36260) supplies
the mandatory executable startup-state helper in the future default templates
without rewriting historical per-version recipes. Native candidate images used
its commit `6ca15f3d919325a27930907bd09c000b17b59e69` **plus a local
`findutils` dependency/test repair for Noble and Azure Linux 3**.
That repair is not yet in the published companion PR. Do not equate its current
published head with the exact tested recipes or omit this delivery dependency.

### Not yet release-qualified

| Gate | Why it remains separate |
| --- | --- |
| Live guarded teardown, interrupted cleanup and same-Node reinstall | The current repair has local tests and render/CI checks, not real API-server/RBAC/namespace deletion, cordoned-node scheduling, or post-reinstall new-mount qualification |
| Actual extension manual/automatic upgrade and release rollback | Native Helm/image changes do not exercise platform registration, release trains or extension-agent behavior |
| Older published driver/schema and partial-fleet rollback | A reverse client switch on the candidate does not qualify mixed-release compatibility |
| Jammy and arm64 | The November 30 native campaign covers Noble and Azure Linux 3 on amd64 only |
| AKS scale-out, managed node lifecycle and surge retirement | Source support and fixture reboots do not prove these platform operations |
| Full negative/admission matrix and real Node garbage collection/legacy ownership migration | Focused unit/verifier/native cases do not replace the remaining integration matrix |
| Product support policy | Allowed skew, package retention, urgency and adoption-lag commitments need explicit decisions |

Helm installs CRDs from `crds/` but does not upgrade existing CRDs automatically.
Review the [schema upgrade instructions](../charts/README.md#upgrade) with the matching
release. Do not infer that downgrading the chart safely downgrades persisted
state or an already activated kernel client.

## Decisions requested from reviewers

| Decision | Proposed contract | Approval does not imply |
| --- | --- | --- |
| Safety and user experience | Preserve running application I/O and cleanup; allow compatible CSI Pod replacement | Preserving every CSI Pod UID |
| Adoption mechanism | Prefer natural completion and verified in-place switching; retain explicit maintenance recovery | Reboot on every upgrade or unlimited permission to disrupt workloads |
| Failure ownership | Retain uncertain/failed switches until fresh evidence resolves them | A timer or leader failover can free a slot unconditionally |
| Teardown ownership | Stop new grants and retain recovery resources until reservations and Node obligations retire | An empty PV inventory alone authorizes deleting the activation ledger |
| Operational policy | Show actual runtime and deferral; define an explicit urgent-maintenance path and supported skew | A finite adoption deadline while every existing mount may live forever |
| Release readiness | Complete the named packaging/platform/support gates before claiming release support | Registering or publishing an extension merely because code review is approved |

Reviewers should be able to answer: Where can a new mount race a switch? Which
identity survives each failure? Who owns the cordon and reservation? Which
version is actually loaded? What prevents teardown from losing recovery
ownership? Which evidence is current, and which claim remains unqualified?

## File map

This inventory covers all **81 non-vendor paths** in #398 at the
`15d37bf7` snapshot: implementation, tests, Helm templates, direct-install
mirrors and documentation. These are not 81 independent runtime mechanisms.
Review the canonical code/templates first, then their tests and generated parity.

Each table entry links directly to that file's diff in
[implementation review #398](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files).
These links follow the PR's current head; the reading paths above still link to
complete source files.

The **428 vendor files** are already in the review base and therefore absent
from #398's diff: 427 added `client-go` dependency files plus the package list in
[`vendor/modules.txt`](../vendor/modules.txt). Dynamic clients, shared informers,
listers, leader election and retry helpers expand the vendored package closure.
They remain in the combined #382 diff. `go.mod` and `go.sum` are unchanged
relative to `development`. This is generated dependency material, not 428
additional hand-authored feature files or an unrelated dependency-version upgrade.

### Runtime and protocol

| Files | Why they change / evidence to inspect |
| --- | --- |
| [azurelustre.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-60227b1e2cf1a41ff189c6809111c9d0a5a2ee1f8beb2c411847fd887610cd78) | Driver options, Kubernetes clients and background lifecycle wire the new services into the existing driver |
| [main.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-356297816cac3f403b54a4c005b3863019e38a62a20155c3ced998da55c104df), [main_test.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-fb0af19d84add3e512ad7f9856a65ef73c424e6f592ad3921c63b5165d2066cd) | Explicit status-controller/loader roles, startup-directory arguments and activation-guard flag; test command-line contracts |
| [entrypoint.sh](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-f98bf57257c2a43685cee905af88f86b476fbfcb02db266fdf91a9851cbe23ad) | Preserve resident runtime; role-specific startup, package repair, cached offline preparation and explicit activation operations |
| [startupState.sh](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-6acc8df91fd03051fa47473cd777b527d70ec5e6cbcbb741744e3f50ce606f48) | Atomic loader startup records and identity/freshness checks for driver readiness and loader liveness |
| [readinessProbe.sh](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-2e6d818c26fc4bbeca094a69abc10a07320a71b1d655efd02b8ed6ec04157ee5) | Readiness reflects the role's startup/runtime state rather than treating CSI liveness as client readiness |
| [node_startup.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-d334a548d22a6321b30262e4e8083f62e98970e9932dbb75448b73e9e067311e), [node_startup_test.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-fa2a1b37db32cd4bdf553f8137e9b8b5ad0d9853afe1e5770cfd5bc5a313bda1) | Keep cleanup available while userspace retries; require fresh supported runtime for new mounts and startup-taint removal |
| [node_fact_reporter.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-a2d97945f6427b8866a9de42d513908e4e1f5c15668da7d3ad60b4c7dab13b03), [node_fact_reporter_test.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-61c2bc1794510761894035d39d53519c44be58c39ab4f9d87aa04e027f7d5a74) | Publish actual runtime/container identities and fresh Node-bound facts; test replacement and ownership boundaries |
| [node_status_service.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-06f1186a4c2bd670cc2f503cfd7d1b2a24618f8f192a0079d2c414f802d254ad), [node_status_service_test.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-2726c056a2ace41c70de7ee1892461f544c86b66676c4874448e4a72ad826471) | HA leader election, follower readiness and stalled-reconcile health without making node Pods own controller leadership |
| [node_status_controller.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-715b3865fa1f2d580ffd683eb5c47ec59cc7bfecc06af149cae7acb25b195ceb), [node_status_controller_test.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-a478caa9ff52d8616f26a7ee2daa1e1ae5c19ad679b36425be650bef74bcad62) | Reconcile desired policy and current facts into compatibility decisions and operational status |
| [node_status_scaling_test.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-a2d8289fdd9c43abe5d00d7cec2db46aff24bf5eb5cdee40f77799ba67f3ff49), [node_status_scheduling_test.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-502ddea038ee8966138cff7ffd51a87d7d5457f1102260fa08fdb059bbc47ffe) | Exercise fleet reconciliation, scheduling eligibility and identity transitions; these are not live AKS scale-out qualification |
| [node_image_policy_test.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-0e4baf002cb6d49ddcbdee6c1cb5bc9be850c16674e4e8ac8556844713924dd3) | Policy parsing and immutable image/client compatibility cases prevent desired-image assumptions |
| [node_mount_admission.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-76fea367aa0c6836ac069fe4d0b292d0981da96804d2646aa473985bac732bbe), [node_mount_admission_test.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-587ff2ac8e6007e9a5921423c8f1dd7070dea5360b1108576a75b673b1e6d40b) | Optional new-mount admission rejects stale/mismatched policy and facts without disabling existing-mount cleanup |
| [nodeserver.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-2a82a136ba400763be3181c4515d344f6c4608621b60229f90f5f4bc3caa3450), [nodeserver_test.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-20f80bb076da71a7863cc8a41891c18b9de85f1c6cf679a315538c2bb29d4053) | Integrate startup, admission and activation exclusion at new `NodePublishVolume`; preserve already-mounted idempotency |
| [client_activation.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-5b9870deec3be5f441d9432ae3980f524316ae6e344c31ed2dc8c8e2507abe2a) | Shared validated policy, phases, request identities and private-file protocol keep coordinator and loader consistent |
| [node_activation_budget.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-b8808a1be7bd185838be62cd379ff6df175267c0cb5efaede63546997e6962ea), [node_activation_budget_test.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-75211b31ad7f8ce23cd6a22c4b39d7b748918ed119cf8bf26f0152b5b0160731) | Cluster-wide reservations and fenced cordon/release prevent oversubscription; the shared-Lease pause serializes teardown against new grants |
| [predelete.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-0df6dfcc7889ef8d22aa37a978967b4d68c41d0e51e06fb6e56fb50c837f5799), [predelete_test.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-225865c93c455b0bebd76ec6157c288273d7ee656e2298ec45819fe8d2a4611d) | Serialize teardown against new grants using the existing ledger; refuse removal until Node ownership retires, and retain recovery state across failed attempts |
| [node_activation_controller.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-09e9f9a6261b5a41aa86c1e24e64bf87e459a7dea5869c1c9ac6414bd62ed4f5) | Select eligible nodes, manage waiting/deferral/completion, preserve external cordons and retain uncertain switches |
| [node_activation.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-55d42f540f4e711c402189fb7352721f74d515db862859d379b87ad980919360), [node_activation_test.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-d097b12e95d637316b51654e643942ad938d1002ef0f273b58791ca82578268e) | Local mount exclusion, complete visible-mount inventory, intent ordering and fresh load-permission broker; controller/node transition cases |
| [client_activation_loader.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-dbe5aed7a12b8a8adeaedce19bbb55d52da848e66d961f67cec1fe0ccf35c467), [client_activation_loader_test.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-eb7d5cda8d2614c7b1c1215492778110a0a80e3ce587e5f5f841540ebeb95943) | Credential-free offline switching, supported cached recovery and owned interrupted-bootstrap resume; reject foreign or changed evidence |
| [Dockerfile](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-91cb2a1bf799588cc777982830dbbd1c6fb2fa1061dde26cd175e3d984cbe943), [Dockerfile.azurelinux3](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-210129ead87f9f92a3fcc67f06b563cfbbd72c52a744dd18910bb38a7d572458) | Package the executable startup helper and mount/unmount/timeout tools so cleanup is available before Lustre installation |

### Helm delivery

| Files | Why they change / evidence to inspect |
| --- | --- |
| [values.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-b393cb8f5db224894bc6dfe9d37cfcc5852dd2fc4658fceaeb65ae891438fe0a), [values.schema.json](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-5ae25df4e8405528356ef41fc3f49d50653f9ac6c1536b8ee81568d55f18d6d5) | Declare and validate rollout, compatibility, startup and activation settings; retain legacy rolling-budget override precedence |
| [_helpers.tpl](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-4046d1301661fc14f192ed7dbe531b435638f57b32262c3ebdcf1301de956359) | Centralize validated template settings and shared naming so flavors agree |
| [compatibility-policy-configmap.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-bf9658d30d3437419521ff5236cb2cea5d3031135d9210ef19a97ec1616c254d) | Project desired/support/admission/activation policy rather than hard-coding it into image behavior |
| [node-daemonset-jammy.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-f15e9f8d179edb92043795d7f66d7e3d4468480db45c430146a0c2b05c5ed7be), [node-daemonset-noble.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-65f26b2af264bda2ac2b2c44fed7c019f57e5efdd31342c3c4f7889413189cdb), [node-daemonset-azurelinux3.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-dc9eebe5e8c0de47fb3a40df444058efebf815cd105a284c00c150093684b12d) | Keep all flavors aligned: rollout strategy, driver/loader roles, private state, projected policy and credential separation |
| [node-status-role.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-af5bb0dd5ddbc8e486d32fc9e5a62717207d609e868b16ded0927b384b869559), [node-status-rolebinding.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-655659a75b36750bb948e60facf08e40cd437edd99ec6239677fabfffd694a45) | Grant node-fact/status access without granting election-namespace ownership |
| [status-controller-deployment.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-3339e8dddea668a37f4e9ae0c4e0045b7a26bafef0b4487f3c8e27378792bb30), [status-controller-pdb.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-418d7fd907d4728cab9e0d46abacef78d31dfa83e95add8eeff477b157ced794) | Run two controller replicas with health and disruption settings distinct from node serving |
| [status-controller-namespace.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-ad64e748bae37368b7fb54e3977946fd3b992cebbb3233267e0f2a575c62a66e), [status-controller-rbac.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-357689c0a54b5724a636f9e64cc65d94217344fe5cb1cd167b00da94e9bee4dc) | Separate election/budget authority from node-fact writers and grant reconciliation permissions |
| [predelete-guard-job.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-9f63390755580dd8670f860e2dfd9abfda8ef66bf23e47eb273777700909d74d), [predelete-guard-rbac.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-48572f400704dfe79613dbfb2d014c1cbebc8d3dc3cc87780eed193b9e3a3bf3), [predelete-guard-activation-rbac.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-8e144765795f721c9f4246242176909ad612608cea1d24364a116b716885c351) | Run the typed guard on manually cordoned nodes without changing their cordons; retain scoped ledger permissions until control-namespace cleanup so interrupted Helm deletion can be retried |
| [NOTES.txt](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-06d509bfbc34f3f931b6e59b3dd775a9b3a1311c39e66baa88277b4b9f99c15f) | Explain guard diagnostics, durable activation pause and retained-permission lifetime in rendered install guidance |
| [azurelustrenodestatuses.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-550cdc22cf2cdf6ee1e96a352a6b05ed88e79d46a1b344caed85622e2337efa3) | Persist compatibility/activation visibility with a structural schema; review CRD lifecycle separately from Helm values |

### Direct-manifest and script parity

| Files | Why they change / evidence to inspect |
| --- | --- |
| [azurelustre-compatibility-policy.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-7cb4eb615d37b07b6c166e2bdf80c248ed6fc6888161e14c481d7970bcccb32e), [azurelustrenodestatus-crd.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-21cf523a3dc08fe749992c2d976c61aadf45589f8efcf87f09325d9e93eb6987) | Direct installs receive the same policy shape/defaults and status schema |
| [csi-azurelustre-node-jammy.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-bd755fdbac0ddd64e9482266c310d4e1693d6150bc326507715c100724be80dd), [csi-azurelustre-node-noble.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-74b69a9980beba4d53839be6df1b34b4cb16072c51f1c4c8b29697006bdb0d80), [csi-azurelustre-node-azurelinux3.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-6beae35264fae5ebbd09584ba1660e702c498a0f78dd30721c364d005b3f6ce1) | Mirror the runtime/startup/rollout contract across all directly installed flavors |
| [csi-azurelustre-status-controller.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-54ef0f351e20d05589d98faf3204dcc106616a2346a94ad583f5911ede4d5ff8), [pdb-csi-azurelustre-status-controller.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-abd97ee375f78faaf3f5236ed530387a03533090b91411b293cacb278250bdcd) | Mirror HA status-controller deployment and disruption protection |
| [namespace-csi-azurelustre-status-controller.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-914b7098a3c6c15d009b777da81c32661ac98f1e8d36bf7d299827436c0d65ef), [rbac-csi-azurelustre-status-controller.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-055bef462ccfb8357e5f86577af0a790d3f6c9568bd92303e05f6889fae45c19), [rbac-csi-azurelustre-node.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-07e303e3c6623a9158513be2c5a0c4b6c9d672d5f7ee5564da26163049355ef6) | Mirror namespace and permission boundaries, including coordination and node facts |
| [install-driver.sh](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-93faf851640d57b1e6b8012fefff73ca0c32ca075d47e23a3a6b0a1d4c73009d), [uninstall-driver.sh](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-e5c6a01a54f67d62d052ac213abfb53293b718e7e9409c04ccc4fb8eb67c82fe), [scripts_test.go](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-887d032de6aa53b4fcdce1848ff40b5e620d561ced2568dbaf9f271aa424dce4) | Install/clean up the additional resources in the supported order and test script behavior |
| [csi-azurelustre-predelete-guard.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-6091bf30ced60db3dec05972bc3da5090393a0a1775efaa90738645b7a92fafc), [rbac-csi-azurelustre-predelete-guard.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-40d48628e91a44aadd7929f16a41e1b67e847d8bb2670d023a3f26da1df1ac96), [rbac-csi-azurelustre-predelete-activation.yaml](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-ca8ad362234a9d8b90c4125809d511e8698b5a009fd61660525dd452e21fbfdc) | Mirror the Helm guard for direct uninstall without relying on a healthy status-controller Pod or duplicating state parsing in shell |

### Regression gates and runbooks

| Files | Why they change / evidence to inspect |
| --- | --- |
| [verify-entrypoint-safety.sh](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-b8d3bf0be442bc8b6e73065e1207edf40d3915b0c95b1ef6de4235f1f49e410a) | Shell fixtures check resident-runtime preservation, interrupted setup and explicit activation boundaries |
| [verify-status-controller.sh](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-77c2fe6404173b6440a650377ad38c0127a76f63536b2b5dce6eeaf6c09b391b) | Validate controller deployment, roles, health and static resource contracts |
| [verify-helm-chart-files.sh](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-9f7a67e9d7cd6300d871fb2ad036e723a93a350f5a7b2e4483df79adf3d22978) | Check chart rendering, defaults/overrides and direct-manifest parity |
| [verify-native-client-packages.sh](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-198a49e55a2944faaf34592bb48ca6628d09634fdcf0285a9c5e7c90bca5be2a) | Check version-named native packages and offline preparation/replacement behavior |
| [update-test.sh](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-255c0134f1730b66ffb474c03e65527efb4766e2b0708b013c6043b9c67a8a37), [utils.sh](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-a0fa7bbd47073ff2e39e987dde551947c8f2484e8ac3685844db21f9d8b0eec6) | Track actual rollout/runtime and workload continuity instead of assuming image updates prove module adoption |
| [verify-long-haul-upgrade.sh](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-72b684e6cb2a5ea6dab09dcb66f7c3969562df974de227af22f6cefa06f1fa88), [verify-all.sh](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-a2f5f4a07aa79222c02e130d54bd9c7d816b9332d37736cd359db503303018c5) | Validate the upgrade harness and register the entrypoint/upgrade gates in standard verification |
| [verify-predelete-guard.sh](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-971b80d6c1fa942fdf638f1255632a494734b9d01f82a13b1af7364f17a8e458) | Verify Helm permissions/wiring and that failed direct guards prevent destructive teardown, including with the PV-only force option |
| [csi-upgrade-review.md](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-bc47f7925bf14f0bb8999fe51eebe8b23609159ee5a0e17e5f8daa9a5b9152bd) | Provide current review navigation, ownership boundaries, evidence limits and the complete non-vendor file inventory |
| [charts/README.md](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-eb42cbabebf5c0ff17d5329ad0ab72bb01d940c0bca073e28e7c66739d36ce30) | Explain delivery versus activation, settings, admission rollout, ownership and CRD lifecycle |
| [csi-debug.md](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-570f368327dcdf91ad0a473d882bdfaa802301eb08590763766f7f842dab708f) | Give workload-pause, observation and fail-closed recovery guidance without recommending blind Pod restarts |
| [csi-dev.md](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-9fb8cfa15885db541e4271107c798835a1ddea469f020aaf0ac829fbd169108a) | Document development/qualification expectations and relevant verifiers |
| [install-csi-driver.md](https://github.com/kubernetes-sigs/azurelustre-csi-driver/pull/398/files#diff-4105ac90686a103a739512716cc2662785f212f416ec734a11f0dcef00f92594) | Keep installation and staged-versus-rolling upgrade instructions consistent with delivered resources |
