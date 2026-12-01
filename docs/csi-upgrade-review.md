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
| [azurelustre.go](../pkg/azurelustre/azurelustre.go) | Driver options, Kubernetes clients and background lifecycle wire the new services into the existing driver |
| [main.go](../pkg/azurelustreplugin/main.go), [main_test.go](../pkg/azurelustreplugin/main_test.go) | Explicit status-controller/loader roles, startup-directory arguments and activation-guard flag; test command-line contracts |
| [entrypoint.sh](../pkg/azurelustreplugin/entrypoint.sh) | Preserve resident runtime; role-specific startup, package repair, cached offline preparation and explicit activation operations |
| [startupState.sh](../pkg/azurelustreplugin/startupState.sh) | Atomic loader startup records and identity/freshness checks for driver readiness and loader liveness |
| [readinessProbe.sh](../pkg/azurelustreplugin/readinessProbe.sh) | Readiness reflects the role's startup/runtime state rather than treating CSI liveness as client readiness |
| [node_startup.go](../pkg/azurelustre/node_startup.go), [node_startup_test.go](../pkg/azurelustre/node_startup_test.go) | Keep cleanup available while userspace retries; require fresh supported runtime for new mounts and startup-taint removal |
| [node_fact_reporter.go](../pkg/azurelustre/node_fact_reporter.go), [node_fact_reporter_test.go](../pkg/azurelustre/node_fact_reporter_test.go) | Publish actual runtime/container identities and fresh Node-bound facts; test replacement and ownership boundaries |
| [node_status_service.go](../pkg/azurelustre/node_status_service.go), [node_status_service_test.go](../pkg/azurelustre/node_status_service_test.go) | HA leader election, follower readiness and stalled-reconcile health without making node Pods own controller leadership |
| [node_status_controller.go](../pkg/azurelustre/node_status_controller.go), [node_status_controller_test.go](../pkg/azurelustre/node_status_controller_test.go) | Reconcile desired policy and current facts into compatibility decisions and operational status |
| [node_status_scaling_test.go](../pkg/azurelustre/node_status_scaling_test.go), [node_status_scheduling_test.go](../pkg/azurelustre/node_status_scheduling_test.go) | Exercise fleet reconciliation, scheduling eligibility and identity transitions; these are not live AKS scale-out qualification |
| [node_image_policy_test.go](../pkg/azurelustre/node_image_policy_test.go) | Policy parsing and immutable image/client compatibility cases prevent desired-image assumptions |
| [node_mount_admission.go](../pkg/azurelustre/node_mount_admission.go), [node_mount_admission_test.go](../pkg/azurelustre/node_mount_admission_test.go) | Optional new-mount admission rejects stale/mismatched policy and facts without disabling existing-mount cleanup |
| [nodeserver.go](../pkg/azurelustre/nodeserver.go), [nodeserver_test.go](../pkg/azurelustre/nodeserver_test.go) | Integrate startup, admission and activation exclusion at new `NodePublishVolume`; preserve already-mounted idempotency |
| [client_activation.go](../pkg/azurelustre/client_activation.go) | Shared validated policy, phases, request identities and private-file protocol keep coordinator and loader consistent |
| [node_activation_budget.go](../pkg/azurelustre/node_activation_budget.go), [node_activation_budget_test.go](../pkg/azurelustre/node_activation_budget_test.go) | Cluster-wide reservations and fenced cordon/release prevent oversubscription; the shared-Lease pause serializes teardown against new grants |
| [predelete.go](../pkg/azurelustre/predelete.go), [predelete_test.go](../pkg/azurelustre/predelete_test.go) | Serialize teardown against new grants using the existing ledger; refuse removal until Node ownership retires, and retain recovery state across failed attempts |
| [node_activation_controller.go](../pkg/azurelustre/node_activation_controller.go) | Select eligible nodes, manage waiting/deferral/completion, preserve external cordons and retain uncertain switches |
| [node_activation.go](../pkg/azurelustre/node_activation.go), [node_activation_test.go](../pkg/azurelustre/node_activation_test.go) | Local mount exclusion, complete visible-mount inventory, intent ordering and fresh load-permission broker; controller/node transition cases |
| [client_activation_loader.go](../pkg/azurelustre/client_activation_loader.go), [client_activation_loader_test.go](../pkg/azurelustre/client_activation_loader_test.go) | Credential-free offline switching, supported cached recovery and owned interrupted-bootstrap resume; reject foreign or changed evidence |
| [Dockerfile](../pkg/azurelustreplugin/Dockerfile), [Dockerfile.azurelinux3](../pkg/azurelustreplugin/Dockerfile.azurelinux3) | Package the executable startup helper and mount/unmount/timeout tools so cleanup is available before Lustre installation |

### Helm delivery

| Files | Why they change / evidence to inspect |
| --- | --- |
| [values.yaml](../charts/latest/azurelustre-csi-driver/values.yaml), [values.schema.json](../charts/latest/azurelustre-csi-driver/values.schema.json) | Declare and validate rollout, compatibility, startup and activation settings; retain legacy rolling-budget override precedence |
| [_helpers.tpl](../charts/latest/azurelustre-csi-driver/templates/_helpers.tpl) | Centralize validated template settings and shared naming so flavors agree |
| [compatibility-policy-configmap.yaml](../charts/latest/azurelustre-csi-driver/templates/compatibility-policy-configmap.yaml) | Project desired/support/admission/activation policy rather than hard-coding it into image behavior |
| [node-daemonset-jammy.yaml](../charts/latest/azurelustre-csi-driver/templates/node-daemonset-jammy.yaml), [node-daemonset-noble.yaml](../charts/latest/azurelustre-csi-driver/templates/node-daemonset-noble.yaml), [node-daemonset-azurelinux3.yaml](../charts/latest/azurelustre-csi-driver/templates/node-daemonset-azurelinux3.yaml) | Keep all flavors aligned: rollout strategy, driver/loader roles, private state, projected policy and credential separation |
| [node-status-role.yaml](../charts/latest/azurelustre-csi-driver/templates/node-status-role.yaml), [node-status-rolebinding.yaml](../charts/latest/azurelustre-csi-driver/templates/node-status-rolebinding.yaml) | Grant node-fact/status access without granting election-namespace ownership |
| [status-controller-deployment.yaml](../charts/latest/azurelustre-csi-driver/templates/status-controller-deployment.yaml), [status-controller-pdb.yaml](../charts/latest/azurelustre-csi-driver/templates/status-controller-pdb.yaml) | Run two controller replicas with health and disruption settings distinct from node serving |
| [status-controller-namespace.yaml](../charts/latest/azurelustre-csi-driver/templates/status-controller-namespace.yaml), [status-controller-rbac.yaml](../charts/latest/azurelustre-csi-driver/templates/status-controller-rbac.yaml) | Separate election/budget authority from node-fact writers and grant reconciliation permissions |
| [predelete-guard-job.yaml](../charts/latest/azurelustre-csi-driver/templates/predelete-guard-job.yaml), [predelete-guard-rbac.yaml](../charts/latest/azurelustre-csi-driver/templates/predelete-guard-rbac.yaml), [predelete-guard-activation-rbac.yaml](../charts/latest/azurelustre-csi-driver/templates/predelete-guard-activation-rbac.yaml) | Run the typed guard on manually cordoned nodes without changing their cordons; retain scoped ledger permissions until control-namespace cleanup so interrupted Helm deletion can be retried |
| [NOTES.txt](../charts/latest/azurelustre-csi-driver/templates/NOTES.txt) | Explain guard diagnostics, durable activation pause and retained-permission lifetime in rendered install guidance |
| [azurelustrenodestatuses.yaml](../charts/latest/azurelustre-csi-driver/crds/azurelustrenodestatuses.yaml) | Persist compatibility/activation visibility with a structural schema; review CRD lifecycle separately from Helm values |

### Direct-manifest and script parity

| Files | Why they change / evidence to inspect |
| --- | --- |
| [azurelustre-compatibility-policy.yaml](../deploy/azurelustre-compatibility-policy.yaml), [azurelustrenodestatus-crd.yaml](../deploy/azurelustrenodestatus-crd.yaml) | Direct installs receive the same policy shape/defaults and status schema |
| [csi-azurelustre-node-jammy.yaml](../deploy/csi-azurelustre-node-jammy.yaml), [csi-azurelustre-node-noble.yaml](../deploy/csi-azurelustre-node-noble.yaml), [csi-azurelustre-node-azurelinux3.yaml](../deploy/csi-azurelustre-node-azurelinux3.yaml) | Mirror the runtime/startup/rollout contract across all directly installed flavors |
| [csi-azurelustre-status-controller.yaml](../deploy/csi-azurelustre-status-controller.yaml), [pdb-csi-azurelustre-status-controller.yaml](../deploy/pdb-csi-azurelustre-status-controller.yaml) | Mirror HA status-controller deployment and disruption protection |
| [namespace-csi-azurelustre-status-controller.yaml](../deploy/namespace-csi-azurelustre-status-controller.yaml), [rbac-csi-azurelustre-status-controller.yaml](../deploy/rbac-csi-azurelustre-status-controller.yaml), [rbac-csi-azurelustre-node.yaml](../deploy/rbac-csi-azurelustre-node.yaml) | Mirror namespace and permission boundaries, including coordination and node facts |
| [install-driver.sh](../deploy/install-driver.sh), [uninstall-driver.sh](../deploy/uninstall-driver.sh), [scripts_test.go](../test/deploy/scripts_test.go) | Install/clean up the additional resources in the supported order and test script behavior |
| [csi-azurelustre-predelete-guard.yaml](../deploy/csi-azurelustre-predelete-guard.yaml), [rbac-csi-azurelustre-predelete-guard.yaml](../deploy/rbac-csi-azurelustre-predelete-guard.yaml), [rbac-csi-azurelustre-predelete-activation.yaml](../deploy/rbac-csi-azurelustre-predelete-activation.yaml) | Mirror the Helm guard for direct uninstall without relying on a healthy status-controller Pod or duplicating state parsing in shell |

### Regression gates and runbooks

| Files | Why they change / evidence to inspect |
| --- | --- |
| [verify-entrypoint-safety.sh](../hack/verify-entrypoint-safety.sh) | Shell fixtures check resident-runtime preservation, interrupted setup and explicit activation boundaries |
| [verify-status-controller.sh](../hack/verify-status-controller.sh) | Validate controller deployment, roles, health and static resource contracts |
| [verify-helm-chart-files.sh](../hack/verify-helm-chart-files.sh) | Check chart rendering, defaults/overrides and direct-manifest parity |
| [verify-native-client-packages.sh](../test/deploy/verify-native-client-packages.sh) | Check version-named native packages and offline preparation/replacement behavior |
| [update-test.sh](../test/long-haul/update-test.sh), [utils.sh](../test/long-haul/utils.sh) | Track actual rollout/runtime and workload continuity instead of assuming image updates prove module adoption |
| [verify-long-haul-upgrade.sh](../hack/verify-long-haul-upgrade.sh), [verify-all.sh](../hack/verify-all.sh) | Validate the upgrade harness and register the entrypoint/upgrade gates in standard verification |
| [verify-predelete-guard.sh](../hack/verify-predelete-guard.sh) | Verify Helm permissions/wiring and that failed direct guards prevent destructive teardown, including with the PV-only force option |
| [csi-upgrade-review.md](csi-upgrade-review.md) | Provide current review navigation, ownership boundaries, evidence limits and the complete non-vendor file inventory |
| [charts/README.md](../charts/README.md) | Explain delivery versus activation, settings, admission rollout, ownership and CRD lifecycle |
| [csi-debug.md](csi-debug.md) | Give workload-pause, observation and fail-closed recovery guidance without recommending blind Pod restarts |
| [csi-dev.md](csi-dev.md) | Document development/qualification expectations and relevant verifiers |
| [install-csi-driver.md](install-csi-driver.md) | Keep installation and staged-versus-rolling upgrade instructions consistent with delivered resources |
