# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [1.5.0] - Unreleased

### Added
- **Action results** — a `facets_actions` action with a `title` can return one JSON object to Facets.

  The schema is **not** in Terraform. A module declares the actions that return output in its `facets.yaml`, keyed by the action's `name`, each with a registered output type:

  ```yaml
  actions:
    scale_up:
      output_type: '@outputs/scale_result'
  ```

  Facets validates the result strictly against that output type's attributes, and fails the run on any mismatch. `raptor module validate` checks the `facets.yaml` declaration against the module's `facets_actions` before upload.

  The provider's part is the plumbing, on the Task of **every action that sets `title`**, and only there:
  - the annotation `facets.cloud/action-name`, the raw `name`;
  - the annotation `facets.cloud/action-title`, the `title`;
  - a `facets_result` Task result;
  - `FACETS_RESULT_FILE=$(results.facets_result.path)` as the last env of every step.

  An action without `title` gets none of it: its Task is exactly what 1.4 rendered (a test compares it with v1.4.0's output), it returns nothing, and upgrading plans no change for it. That costs nothing, because an action without `title` cannot be declared in `facets.yaml` `actions:` anyway (`raptor module validate` requires `title` for a declared action).

  The script writes one JSON object there, of about 1 KB at most. Tekton carries it in each step container's termination message, and Kubernetes splits 12 KiB per pod across all of the pod's containers, Tekton's two init containers included. A step's budget is `min(4096, 12288 / (steps + 2))` bytes, less Tekton's own entries and the JSON escaping: about 4 KB for one step, 3 KB for two.

  ```
  script  ->  $FACETS_RESULT_FILE  ->  Task result facets_result  ->  TaskRun status.results  ->  Facets validates against facets.yaml actions.<name>.output_type
  ```

  - `FACETS_RESULT_FILE` is reserved on every action, with `title` or without: a step that sets it fails validation. So adding `title` never turns a working step into a rejected one.
  - Renaming a declared action starts a new result history: Facets keys history on the action's `name`, so the old history stays under the old name and the renamed action starts empty. Changing only `title` keeps it.
  - Steps share one result file: a plain `>` from a later step replaces an earlier one. Merge with `jq '. + {k: $v}' "$FACETS_RESULT_FILE"` to build the object across steps.
  - Not added to the deprecated `facets_tekton_action_kubernetes` or `facets_tekton_action_aws`, nor to `facets_scale_actions`.
- **`title` on `facets_actions`** — what Facets shows for the action. Setting it makes `name` an identifier, and then `name` must be snake_case (`^[a-z][a-z0-9_]{0,62}$`); a violation fails the plan. It also switches the result plumbing on. Only an action with a title and a snake_case name can be declared in `facets.yaml` `actions:`, and so return a result.

  Without `title` (old style), `name` is not checked and works as before. The plan warns on create and on rename. Adding `title` to an existing action is one in-place update that adds the plumbing; removing it is one in-place update that drops it.
- **`result_contract`** (computed) — the result plumbing on the Task. Planned from `title`: `v1` when it is set, null when it is not, and unknown (`known after apply`) while `title` itself is unknown, so the apply decides from the real value and never disagrees with the plan. Read records what the Task carries: `v1` for all of it, null for none of it, `""` for only part of it. A Task that disagrees with its title is updated in place; one that agrees plans nothing.

### Changed
- **`facets_actions` Task names are fixed at creation.** `task_name` (and with it `id` and `credentials_secret`) is chosen in Create and kept in state; `UseStateForUnknown` keeps all three known in update plans. New actions hash resource kind, resource name, environment and action name. **Existing actions keep their Task and Secret names**: nothing is recreated. State without a `task_name` falls back to the original formula.
- **Import** restores `name` verbatim from the `facets.cloud/action-name` annotation, and restores `title` and `result_contract` from the Task. The Task of an action without `title`, like any Task rendered by an earlier version, has no annotation, so `name` is still left to be supplied, never taken from the lossy `display_name` label.

### Fixed
- **`facets_actions` with the same name on two resources of different kinds collided.** The Task name hashed resource name, environment and action name but not the kind, so `postgres/main` and `redis/main` each declaring `Restart` got one Task. New actions include the kind.
- **`facets_actions` Create silently overwrote another action's Task** when the name was taken. Create now adopts a Task only when its labels and `facets.cloud/action-name` annotation (or `display_name` label, for a Task without the annotation) say it is this action's own. Otherwise it tries `<hash>-2` … `<hash>-20`, then fails with a clear error. The credentials Secret follows the chosen name and is only written once the name is claimed, so another action's credentials are never overwritten.
- **A 1.4 action that dropped out of state would have got a second Task.** After `terraform state rm` or a state reset, Create first adopts the action's Task under the original name formula, as an upgrade with state keeps using it, instead of creating a new one next to it (which the control plane would list as a duplicate action). It adopts only a `facets_actions` Task of the same identity: never a `facets_tekton_action_*` Task (it has a setup-credentials `ref` step) or a `facets_scale_actions` Task (it has the release-type label), which the same apply may be destroying.
- **Renaming a `facets_actions` action failed the apply** with `failed to get current resource … not found`, and orphaned the old Task and Secret. Update derived the Task name again from the new name and looked for a Task under it. Changing `name`, `title`, `facets_resource_name`, `facets_resource.kind` or `facets_environment.unique_name` is now an in-place update of the same Task.
- **`terraform import` of `facets_tekton_action_kubernetes` and `facets_actions` failed with `Value Conversion Error`** on the attributes import cannot reconstruct (`facets_environment`, `facets_resource`, `steps`, `params`, `labels`, ...). Import now writes only the attributes it recovers and leaves the rest null.
- Validation no longer fails with a `Value Conversion Error` when `steps` is a known list with an unknown element, such as `steps = [var.ok ? local.a : local.b]`.
- **`facets_actions` guessed at a Task name it could not know.** With no `task_name` in state and a blank name, resource or environment, refresh and destroy hashed the blanks into the name of a Task that never existed: the lookup found nothing, so refresh dropped the action from state and destroy reported success, both without a word about the Task the action might still have. A name is no longer derived from an incomplete identity. Refresh warns ("Unknown Task name") and keeps the state. Destroy removes the action and warns ("Task not deleted"), naming the action, its resource, environment and namespace, so a Task left in the cluster, which Facets still lists as an action, is visible. An update claims a Task as a create would, adopting the action's own if it finds it.

### Compatibility
**Upgrading plans no change for existing actions.** Every `facets_actions` written for 1.4 has no `title`, and a 1.5.0 plan for it equals its state: no `~ update in-place`, no replacement, Task and Secret names untouched. A later update made for another reason renders its Task just as 1.4 would have, because 1.5.0 renders an action without `title` exactly as 1.4 did.

The one exception is a step that already sets an `env` variable named `FACETS_RESULT_FILE`. The name is now reserved on every action, with `title` or without, so such a module fails validation ("Reserved environment variable") until it renames the variable.

The first change comes only when a module sets `title` on an action (and, with it, a snake_case `name`): one in-place update of the same Task, which adds the result plumbing. Removing `title` again is one in-place update that drops it. `facets_tekton_action_aws`, `facets_tekton_action_kubernetes` and `facets_scale_actions` are unchanged.

An environment that applied a 1.5.0 pre-release, which put the plumbing on every Task, plans one in-place update per action without `title` that drops it again.

### Release notes
**Release order.** Each step needs the one before it:
1. Merge and deploy control-plane #3464, which reads `facets.yaml` `actions:` and collects and validates the results.
2. Tag `v1.5.0`, and make sure the release reaches the provider mirror the control plane's Terraform runners install from.
3. Merge and release raptor #733. From then on `raptor module validate` makes a module that declares `facets.yaml` `actions:` require `facets >= 1.5.0`, which only resolves once step 2 is done.

**Selective releases and the saved lock.** A selective release starts from the environment's saved `.terraform.lock.hcl`. When that lock still pins a 1.4.x `facets` provider and the module requires `facets >= 1.5.0`, the release pipeline falls back from the saved lock and installs 1.5.0, so the release succeeds (tested on a live control plane). A selective release of a module without a `>= 1.5.0` pin keeps the saved 1.4.x lock until the next full release, which is harmless for actions without `title`. A module that sets `title` but pins `facets` below 1.5.0 fails with `Unsupported argument "title"` instead; `raptor module validate` (raptor #733) rejects that pin before upload.

**Rolling back to 1.4.0** is a no-op for an action without `title` that 1.4 created, as long as its `name`, `facets_resource_name` and `facets_environment.unique_name` have not changed since. An action created on 1.5.0, or one that changed any of those three on 1.5.0, has a Task name 1.4 cannot work out: 1.4 derives the name again on every update and ignores `task_name` in state. It still refreshes and destroys such an action, but its next update fails with `failed to get current resource … not found` until the provider is back on 1.5.0. A module with a titled action fails on 1.4 with `Unsupported argument "title"`, so roll back the module too.

## [1.4.0] - 2026-12-10

### Added
- Added `facets_access_role`, `facets_access_group`, and `facets_access_person` to manage access on a Facets control plane. The access resources use the optional `control_plane_url`, `control_plane_username`, and `control_plane_token` provider settings.
- **`facets_scale_actions`** — a paired scale-down and scale-up for a Facets resource: two Tekton Tasks the control plane runs itself, unattended, during `SCALE_DOWN` and `SCALE_UP` releases of a CRD-driven environment. It selects them by `cluster_id` and the new reserved label `facets.cloud/release-type` (`scale-down` / `scale-up`), which only this resource sets.

  **Pairing is enforced, not documented.** Both `scale_down` and `scale_up` are required, so a module cannot ship a scale-down without the scale-up that undoes it. Writes are ordered so no failure leaves a scale-down Task on its own: create and update touch the scale-up first (a failed scale-down create rolls the scale-up back), and delete removes the scale-down first, the scale-up only once it is gone, and the shared Secret last.

  Other details:
  - Task names are `scale-down-<hash>` / `scale-up-<hash>`, the hash taken over `facets_resource_name`, the environment and the stable `name` (plus `-scale-down` / `-scale-up`), not the display names, so renaming the text shown in Facets updates the Tasks in place. The prefix keeps them from colliding with a `facets_actions` displayed as `<name>-scale-down`, whose Task name is the bare hash of the same input. Changing `name`, `facets_resource_name` or `facets_environment` replaces both.
  - Create and update fail when `CLUSTER_ID` is unset: the `na` fallback other actions use would label Tasks the control plane never selects. Plan and validate do not need it.
  - Same step schema, generated labels, `cloud_action` and credentials mechanism as `facets_actions`; one credentials Secret, `facets-action-creds-scale-<hash>` (the `facets-action-creds-` prefix is the only Secret name release pods may write), is shared by both Tasks and deleted with them, on an update that resolves no credentials, and on a failed create that leaves no Task using it. No `params`: the control plane passes none.
  - Either Task missing on refresh, or carrying the wrong `facets.cloud/release-type` or `cluster_id`, removes the pair from state with a warning, and the next apply rewrites it, adopting what is left.
  - Import takes `<namespace>/<scale-down-task>/<scale-up-task>` and rejects a swapped ID or halves of different pairs by checking each Task's labels.
  - **`facets_actions` and `facets_tekton_action_kubernetes` now reject `facets.cloud/release-type` in `labels`** at plan time, compared after sanitization, and the label builder drops it from custom labels as well. A configuration setting it no longer plans; the label meant nothing before the control plane began selecting on it. `facets_tekton_action_aws` has no `labels`.

### Compatibility
Additive. `facets_actions`, `facets_tekton_action_aws` and `facets_tekton_action_kubernetes` are unchanged apart from the `facets.cloud/release-type` guard above, which only rejects a label the control plane never read before.

## [1.3.0] - 2026-09-07

### Added
- **`facets_actions`** — one action resource for every cloud, replacing the need for a separate resource type per provider.

  **Credentials never reach the rendered Task.** Whatever supplies them, the provider writes them to a Kubernetes Secret and attaches it to every step with `envFrom`, so the Task carries only a `secretRef`. Two sources, in precedence order: the `credentials` map on the resource, which a module fills from its own `cloud_account` input, and variables prefixed `FACETS_ACTION_CRED_` in the provider's own environment.

  Only the second also keeps the value out of **Terraform state** — a resource attribute is always persisted before Terraform 1.11's write-only arguments, and `sensitive = true` only redacts CLI output.

  The environment source carries a prerequisite: on a Facets control plane the Terraform runner's environment is a fixed set, and arbitrary variables reach it only through cluster-scoped run configuration that the `raptor` CLI does not expose. That path is unit-tested but has not been exercised against a live control plane; the other two have.

  ```
  runner env  ->  provider (os.Environ)  ->  Secret  ->  envFrom  ->  step env
  ```

  This matters because Terraform persists module outputs and resource attributes to state in plain text, and `sensitive = true` only redacts CLI output — it does not keep a value out of the state file. A credential routed through HCL, including one arriving via a `cloud_account` module output, is therefore written to state. Reading from the environment means Terraform never observes the value at all. The schema offers no attribute that could hold one.

  **Cloud-agnostic by construction.** Because `envFrom` injects a Secret's keys verbatim, the provider never learns what any of them mean. AWS static keys, an assumed-role session, an Azure service principal, Azure managed identity settings and a GCP service account all travel the same path; the module's own script performs whatever login its cloud requires.

  **No StepAction.** That object existed only to inject credentials, and it cannot be made cloud-agnostic: Tekton rejects `env` on a step carrying a `ref` (*"env cannot be used with Ref"*), and `StepActionSpec` has no `envFrom` field. Managing one object instead of two removes the create-rollback, the two-object drift detection, and the partial-failure states that come with keeping a pair in sync.

  Other details:
  - `cloud_action` is now an explicit argument rather than being implied by the resource type, so an action that mutates cloud infrastructure can be gated on `RUN_CLOUD_ACTION` regardless of which cloud it targets.
  - Credential names must be valid C identifiers. Kubernetes injects Secret keys verbatim as variable names and silently skips the rest, reporting it only as a pod event; the provider rejects them at apply time instead.
  - The credentials Secret is owned by a single action, named `facets-action-creds-<task_name>`, and is deleted with it. Per-environment scoping would let two modules supplying different service principals overwrite each other's keys with no error, and left the Secret with no owner to reclaim it.
  - Reconciliation compares exactly before writing, so a plan against unchanged credentials performs no write, and a key a module stops supplying is removed rather than left injecting a revoked credential.
  - Rotation converges through `Read`: credentials appear in no attribute, so nothing would otherwise prompt Terraform to call `Update`.
  - `name` is not reconstructed on import from the `display_name` label, which is sanitized and cannot round-trip a name containing rejected characters.

### Fixed
- **An action name containing a space failed the entire apply**, and the same was true of a resource name, kind or environment name. `display_name`, `resource_name`, `resource_kind`, `environment_unique_name` and `cluster_id` were all written to Kubernetes labels unmodified, so any space or other rejected character produced `metadata.labels: Invalid value`. All generated label values are now sanitized, as are user-supplied label keys and values, asserted against Kubernetes' own `IsValidLabelValue` and `IsQualifiedName`. **This affected `facets_tekton_action_aws` and `facets_tekton_action_kubernetes` and predates this release.**

  Sanitization is lossy but injective: a value that strips to nothing (a name in a non-Latin script) or that exceeds 63 characters falls back to a digest suffix, so two distinct names never collapse onto one label.

  It is also a **no-op on anything Kubernetes already accepts**, so every action that works today keeps the identical label. Without that guard the transformation rewrote legal values — `restart--db` collapsed to `restart-db` — which would have forced an in-place Task update and broken lookups matching on `display_name`. Asserted by a regression test.

### Compatibility
Additive. `facets_tekton_action_aws` and `facets_tekton_action_kubernetes` are unchanged apart from the label fix above, which turns a previously failing configuration into a working one. No schema changes to existing resources.

## [1.2.1] - 2026-05-14

### Fixed
- **`facets_tekton_action_kubernetes` / `facets_tekton_action_aws` lifecycle hardening** (closes #9, #10, #11)
  - **Delete is now idempotent on NotFound** — `terraform destroy` succeeds when the Task or StepAction has already been removed out-of-band (e.g. manual cluster cleanup mid-incident). NotFound is treated as already-deleted; all other error classes (Forbidden, ServerTimeout, InternalServer, etc.) still propagate.
  - **Delete orchestration is best-effort** — if Task delete fails, StepAction delete is still attempted. Both errors aggregate into diagnostics. Combined with NotFound-idempotency, destroy retries are safe end-to-end and no longer leave orphan StepActions.
  - **Read classifies errors via `apierrors.IsNotFound`** — only genuine NotFound responses trigger state removal. Transient apiserver failures (503, 403, ServerTimeout, context cancellation) now surface as diagnostics with state retained, eliminating the silent state-corruption pathway during apiserver outages.
  - **Read detects asymmetric cluster drift** — both Task and StepAction are checked. If exactly one exists, a warning surfaces explaining the asymmetric state and the recovery paths (re-apply after deleting the surviving object, or `terraform import`).
  - **Create rollback on partial failure** — if Task creation fails after StepAction creation succeeded, the StepAction is rolled back. If the rollback itself fails, the next apply self-heals: `CreateResource` adopts existing cluster objects via Get-then-Update (safe because the resource name is a deterministic hash of identity inputs).
  - **Update is Task-first** — if Task update fails, StepAction is never touched and the cluster remains in a coherent pre-Update state (zero divergence). If Task succeeds but StepAction fails, the cluster stays functional because the Task references the StepAction by its immutable `ref.name`; operator re-runs apply to retry the StepAction update only.

### Added
- **Fake-client test harness** at `internal/provider/tekton/testfake/` — a `client-go/dynamic/fake`-backed harness with reactor-based error injection and canonical Task/StepAction fixtures, enabling unit tests of CRUD lifecycle behavior against synthetic apiserver failures without a real cluster.
- 56 unit tests covering each fix as a regression guard (NotFound idempotency, error-class classification, asymmetric drift, Create rollback + AlreadyExists adopt, Task-first Update invariant, Delete orchestration).

### Customer Impact
Closes the recurring "orphan StepAction on disable/enable cycle" failure mode reported by customers running the AWS variant (MoveInSync, CommerceIQ). The Read + Create + Update + Delete fixes eliminate every known pathway by which Tekton resources accumulated as orphans in customer clusters during transient apiserver issues.

### Technical Details
No schema changes. No breaking changes. Diagnostics for partial-failure paths (asymmetric drift, Update divergence) are surfaced as warnings/errors; CI pipelines that gate purely on `terraform apply` exit code will not block on asymmetric-drift warnings — inspect plan output if you need to fail on drift.

## [1.2.0] - 2026-02-02

### Changed
- **Refactored Kubernetes client initialization** to create fresh client per operation
  - Matches terraform-provider-helm best practices for client management
  - No stale client issues - fresh client ensures latest config/credentials
  - Thread-safe - no shared mutable state between operations
  - `terraform validate` and `terraform plan` now succeed without kubeconfig
  - Client errors only occur during actual CRUD operations (`terraform apply`)

### Fixed
- Added nil pointer protection for provider data in AWS resource
  - Prevents panic if provider block is misconfigured
  - Returns clear error message instead of crashing

### Technical Details
This is an internal refactoring with no schema changes. User configurations remain unchanged.
The provider now defers all client creation and validation to CRUD operations, allowing
CI pipelines to validate Terraform configurations without requiring Kubernetes credentials.

## [1.1.1] - 2026-02-02

### Documentation
- Clarify ServiceAccount requirements in `facets_tekton_action_aws` documentation
  - Rewrite "How It Works" section to match Facets-specific style
  - Specify that TaskRuns use `facets-workflows-sa` ServiceAccount in `tekton-pipelines` namespace
  - Simplify Prerequisites to focus on IRSA requirements

## [1.1.0] - 2026-02-02

### Added
- **New Resource: `facets_tekton_action_aws`** for AWS workflow automation
  - IRSA-only authentication with native AWS SDK role chaining via `source_profile`
  - Session name support (configurable or auto-generated) for CloudTrail tracking
  - Cross-account access with secure temporary credentials
  - External ID support for enhanced security
  - Full CRUD operations with import support
- **`cloud_action` label** added to all Tekton Task and StepAction resources
  - `cloud_action=true` for `facets_tekton_action_aws` resources
  - `cloud_action=false` for `facets_tekton_action_kubernetes` resources

### Changed
- **Refactored shared Tekton logic** into reusable `internal/provider/tekton/` package
  - ~70% code duplication eliminated between AWS and Kubernetes actions
  - Unified naming convention for both resource types

### Documentation
- Comprehensive documentation for `facets_tekton_action_aws` at `docs/resources/tekton_action_aws.md`
- Complete working example at `examples/aws/assume-role/`
- Updated README.md with AWS action schema

### Breaking Changes
- `facets_tekton_action_aws` requires IRSA-only authentication (no inline credentials)
- `assume_role` block is required in provider configuration for AWS actions
- Service account must have IRSA role with `sts:AssumeRole` permission

## [1.0.0] - 2026-01-14

### Added
- **Custom Labels Support**: Add optional `labels` attribute to `facets_tekton_action_kubernetes` resource
  - Allows users to add custom Kubernetes labels to Tekton Task and StepAction resources
  - Auto-generated labels (display_name, resource_name, resource_kind, environment_unique_name, cluster_id) take precedence over custom labels
  - Enables better organization and tracking of resources

### Documentation
- Add comprehensive local testing guide
- Update resource documentation with custom labels usage examples

## [0.1.4] - 2024-01-XX

### Fixed
- Corrected `facets_resource` schema for `facets_tekton_action_kubernetes` resource
  - Removed unused `flavor`, `version`, and `spec` fields from schema
  - Only `kind` field is tracked in state (used in resource labels)
  - Other fields can still be provided in configuration but are silently ignored
- Prevents unnecessary plan changes when modifying unused metadata fields

### Migration
No action required. Existing configurations continue to work without changes.
Users can provide `flavor`, `version`, and `spec` fields, but they will be silently ignored.
Only the `kind` field is used by the provider.

### Technical Details
This change leverages Terraform's behavior where unknown attributes in nested objects
are silently ignored. The provider now only tracks the `kind` field in state, which is
the only field actually used in resource labels. Changes to other fields like `flavor`,
`version`, or `spec` will not appear in terraform plan or trigger any updates.

## [0.1.3] - 2024-XX-XX

### Added
- Initial release with `facets_tekton_action_kubernetes` resource
- Initial release with `facets_tekton_action_aws` resource
- Support for Kubernetes-based Tekton workflows
- Support for AWS-based Tekton workflows with AssumeRole
- Automatic credential injection for both Kubernetes and AWS actions

## [1.2.2] - 2026-05-14

### Fixed
- **`facets_tekton_action_kubernetes` — namespace changes now force resource recreation** — Added `RequiresReplace()` plan modifier to the `namespace` attribute. Previously, changing the namespace in Terraform configuration produced `Provider produced inconsistent result after apply: .namespace: was cty.StringVal("tekton-pipelines"), but now cty.StringVal("default")` because the `Update` path overwrote the planned namespace with the prior state value. Kubernetes resources cannot be moved between namespaces, so the correct contract is destroy+recreate. Plans now display `# forces replacement` when the namespace changes. The AWS variant is unaffected (it pins namespace to `tekton-pipelines`).
