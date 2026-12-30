# facets_actions

Manages a Tekton Task for a Facets action, for any cloud or none.

## How it works

The resource creates a single Tekton **Task** in the `tekton-pipelines` namespace (or one you choose). There is no StepAction — see [Why no StepAction](#why-no-stepaction).

Cloud credentials are never configured on the provider and never appear in the rendered Task. The provider collects them, writes them to a Kubernetes Secret, and attaches that Secret to every step with `envFrom`. Each key arrives in the pod as an environment variable under its own name, so the module's script performs whatever login its cloud requires.

```
credential source  ──►  provider  ──►  Secret  ──►  envFrom  ──►  step env
```

The Task carries only a `secretRef`, so no credential is readable by anyone with `kubectl` on the namespace. Whether the value also stays out of **Terraform state** depends on which of the two sources below supplies it.

## Task naming

An action's Task name is chosen **once, when the action is created**, and kept in state (`task_name`) from then on:

- It is the MD5 of the resource **kind**, resource name, environment unique name and action name, so names are unique per environment + kind + resource + action. `postgres/main` and `redis/main` can each declare a `Restart` action without colliding.
- If a Task of that name already exists and belongs to **another** action (its `resource_kind`, `resource_name` or `environment_unique_name` label differs, or its name does: the `facets.cloud/action-name` annotation, or the `display_name` label on a Task without the annotation), it is left untouched and the next name is tried: `<hash>-2`, `<hash>-3`, … up to `<hash>-20`, after which the apply fails with the names it found taken. A Task that is this action's own — left behind by an apply whose state was never saved — is adopted and updated in place, so apply retries are safe.
- The credentials Secret is named after the Task (`facets-action-creds-<task_name>`), so it follows whichever name was chosen. On create the Task is claimed first and the Secret written after, so credentials are never written into a Secret belonging to another action's Task; if the Secret cannot be written, a Task the apply just created is removed again.

Because the name never changes, **renaming an action — or changing `facets_resource_name`, `facets_resource.kind` or `facets_environment.unique_name` — is an in-place update** of the same Task and Secret, with new labels and annotation. Only `namespace` forces replacement. `task_name`, `id` and `credentials_secret` stay known in such a plan rather than showing as `(known after apply)`. Renaming an action that returns a result does start a new result history, though; see [Returning a result](#returning-a-result).

Actions created by earlier provider versions keep the Task and Secret names they already have (those hashed resource name, environment and action name only): upgrading recreates nothing, and an action without `title` plans no change at all; see [Upgrading to 1.5.0](#upgrading-to-150).

## Why the source matters

Terraform persists module outputs and resource attributes to state in plain text. `sensitive = true` only redacts CLI output — [it does not keep a value out of the state file](https://developer.hashicorp.com/terraform/language/state/sensitive-data). So any credential routed through HCL, including one arriving via a module output, ends up in state.

A credential supplied through the provider's own environment (source 2) is never observed by Terraform, so there is nothing for it to persist. One set on the `credentials` attribute (source 1) does.

## Supplying credentials

Two sources, in precedence order.

| # | Source | Credential in state | Status |
|---|---|---|---|
| 1 | `credentials` — a map on the resource, set by the module | **Yes** | Verified |
| 2 | `FACETS_ACTION_CRED_*` in the provider's environment | No | **Prerequisite, see below** |

Either way the provider writes the values to a Kubernetes Secret owned by this action alone, named `facets-action-creds-<task_name>`, and attaches it to every step with `envFrom`. Only the name reaches Terraform state.

The Secret is per action rather than per environment, so two modules in one environment can hold different credentials without overwriting each other, and the Secret is deleted with the action that owns it.

Credentials are meant to be supplied by the **module**, not by whoever configures the resource. A module derives them from its own `cloud_account` input, so nothing credential-shaped appears in the blueprint spec or the UI form.

### 1. Values from the module

```hcl
credentials = {
  AZURE_CLIENT_ID     = var.inputs.cloud_account.attributes.client_id
  AZURE_CLIENT_SECRET = var.inputs.cloud_account.attributes.client_secret
}
```

The module owns the mapping, so an AWS module emits `AWS_*` from its own cloud account and a GCP one emits `GOOGLE_*`. The user configures nothing. The values do **not** appear in the rendered Task, which carries only a `secretRef`, but they **are** written to Terraform state: a resource attribute always is, before Terraform 1.11's write-only arguments, and `sensitive = true` only redacts CLI output. On Terraform 1.11+ this attribute should become write-only, which removes that exposure without changing any module.

### 2. The provider's environment

> [!IMPORTANT]
> **Prerequisite: the Terraform runner must already export these variables, and this path has not been exercised end to end.**
>
> On a Facets control plane the runner's environment is a fixed set. Arbitrary variables reach it only through cluster-scoped Terraform run configuration (`additionalEnvVars`), which is control-plane administration and is not exposed by the `raptor` CLI. Without that, no `FACETS_ACTION_CRED_*` variable is present and the provider falls back to the `credentials` attribute.
>
> The code path is unit-tested; it has not been run against a live control plane. Treat it as the intended end state rather than a supported option today.

Export any variable prefixed `FACETS_ACTION_CRED_` to the process running Terraform. The prefix is stripped:

```bash
FACETS_ACTION_CRED_AWS_ACCESS_KEY_ID=AKIA...       →  AWS_ACCESS_KEY_ID
FACETS_ACTION_CRED_AWS_SECRET_ACCESS_KEY=...       →  AWS_SECRET_ACCESS_KEY
FACETS_ACTION_CRED_AZURE_CLIENT_SECRET=...         →  AZURE_CLIENT_SECRET
FACETS_ACTION_CRED_GOOGLE_APPLICATION_CREDENTIALS=/creds.json
```

The provider does not interpret them. AWS static keys, an assumed-role session, an Azure service principal, Azure managed identity settings and a GCP service account all travel the same path.

Names must be valid C identifiers — letters, digits and underscore, not starting with a digit. Kubernetes injects Secret keys verbatim as variable names and silently skips anything else, reporting it only as a pod event, so the provider rejects such names at apply time instead.

Credentials are scoped to the action: each action's Secret holds exactly the keys its own module supplied, so two actions in one environment can use different accounts, and rotating one never touches the other.

## Rotation

Under source 2 the credential appears in no attribute, so nothing changes when it rotates and Terraform would never call `Update`. The resource therefore reconciles the Secret during `Read` as well.

The reconcile compares before writing, so a plan against unchanged credentials performs no write and needs no update permission. When the values differ, the next plan or apply converges them.

The comparison is exact: a key stored in the Secret that the module no longer supplies counts as a mismatch and is removed. Otherwise a credential that had been revoked upstream would keep being injected through `envFrom` indefinitely.

## Example

```hcl
resource "facets_actions" "stop_database" {
  name         = "stop_database"
  title        = "Stop Database"
  description  = "Stops the database to save compute cost outside business hours"
  cloud_action = true

  facets_resource_name = var.instance_name
  facets_environment   = { unique_name = var.environment.unique_name }
  facets_resource      = { kind = "postgres" }

  steps = [{
    name  = "stop"
    image = "mcr.microsoft.com/azure-cli:2.89.1"

    env = {
      RESOURCE_GROUP = var.inputs.resource_group.attributes.name
      SERVER_NAME    = local.server_name
    }

    script = <<-EOT
      #!/bin/bash
      set -e

      # AZURE_* variables arrive from the credentials Secret via envFrom.
      az login --service-principal \
        --username "$AZURE_CLIENT_ID" \
        --password "$AZURE_CLIENT_SECRET" \
        --tenant   "$AZURE_TENANT_ID" \
        --output none

      az postgres flexible-server stop \
        --resource-group "$RESOURCE_GROUP" \
        --name "$SERVER_NAME"
    EOT
  }]
}
```

The same resource with an AWS step differs only in the image and the script.

## Name and title

Since 1.5.0 an action has two names:

- `title` — what Facets shows, e.g. `Scale Up`. Optional.
- `name` — the action's identifier. **When `title` is set, `name` must be snake_case**: lowercase letters, digits and underscores, starting with a letter, at most 63 characters (`^[a-z][a-z0-9_]{0,62}$`). A violation fails the plan.

An action without `title` is **old style**: `name` is also what Facets shows, and it is not checked. Its Task is rendered exactly as provider 1.4 rendered it — no result plumbing, no annotations — so old-style actions keep working unchanged, including when a module is deployed to a new resource or environment. The plan warns on create and on rename, because an old-style action cannot return a result (see below).

**Every new action should set both.** Converting an existing action — `name = "Scale Up"` to `name = "scale_up"` plus `title = "Scale Up"` — is an in-place update of the same Task ([Task naming](#task-naming)) that adds the result plumbing; nothing is recreated. Removing `title` again is an in-place update that drops the plumbing.

## Returning a result

An action can hand one JSON object back to Facets. The schema does **not** live in Terraform: the module declares the action in its `facets.yaml`, under the action's `name`, with a registered output type:

```yaml
actions:
  db_status:                           # = the facets_actions name, exactly
    output_type: '@outputs/db_status'  # a registered output type
```

```hcl
resource "facets_actions" "db_status" {
  name                 = "db_status"
  title                = "Database Status"
  facets_resource_name = var.instance_name
  facets_environment   = { unique_name = var.environment_unique_name }
  facets_resource      = { kind = "postgres" }

  steps = [{
    name  = "status"
    image = "amazon/aws-cli:2.31.9"
    env   = { DB_INSTANCE_ID = var.db_instance_id }

    script = <<-EOT
      #!/bin/bash
      set -euo pipefail
      STATE=$(aws rds describe-db-instances \
        --db-instance-identifier "$DB_INSTANCE_ID" \
        --query 'DBInstances[0].DBInstanceStatus' --output text)
      jq -n --arg state "$STATE" --arg id "$DB_INSTANCE_ID" \
        '{instance_id: $id, status: $state}' > "$FACETS_RESULT_FILE"
    EOT
  }]
}
```

Only a declared action's result is collected, so a returning action needs a `title` and a snake_case `name` — `raptor module validate` checks the pair against `facets.yaml` before upload. Facets validates the result **strictly** against the output type's attributes: an extra key, a missing key, a wrong type or no result at all marks the run failed.

**What the provider renders on the Task of every action with a `title`**, declared in `facets.yaml` or not — and on no other Task:

- the annotation `facets.cloud/action-name`, the `name` attribute exactly as written (the `display_name` label is sanitized and cannot carry it). It is the action's identity in Facets;
- the annotation `facets.cloud/action-title`, the `title`;
- a Task result `{ name: facets_result, type: string, description: "Facets action result (JSON object)" }`;
- `FACETS_RESULT_FILE=$(results.facets_result.path)` as the last env of every step you declare.

An action without `title` gets none of it, and so cannot return a result — which it could not anyway, since only an action with a `title` can be declared in `facets.yaml` `actions:`. Facets falls back to its `display_name` label, as it always has.

No schema is written to the Task. The `facets.cloud/result-schema` annotation written by pre-release builds of this feature is dropped on the next update.

The computed `result_contract` attribute follows `title`: it is planned as `v1` when `title` is set, null when it is not, and unknown (`known after apply`) while `title` is itself unknown at plan time — the apply then renders from the real value, so the plan and the result never disagree. Read records what the Task carries: `v1` for the whole plumbing, null for none of it, `""` for part of it. A Task that disagrees with its title therefore plans one in-place update, and one that agrees plans nothing.

**Writing the result:**

- Write **one JSON object** to `$FACETS_RESULT_FILE`: the output type's attributes object.
- Keep it to about **1 KB**, which is safe for actions of up to about 8 steps. Tekton carries the result in each step container's termination message. Kubernetes caps that at 4 KiB per container and 12 KiB per pod, and splits the 12 KiB evenly across **all** of the pod's containers, including Tekton's two init containers (`prepare` and `place-scripts`). Each step therefore gets `min(4096, 12288 / (steps + 2))` bytes:

  | Steps | Budget per step container |
  |-------|---------------------------|
  | 1     | 4096 bytes                |
  | 2     | 3072 bytes                |
  | 3     | about 2450 bytes          |

  Tekton's own entries and the escaping of the JSON inside the message (every `"` becomes `\"`) use part of that budget. A result over it is cut short and Tekton silently drops it: the TaskRun still succeeds, with no result (seen on Tekton v1.2.0). Facets spots the cut and fails a declared action's run with "The output is too large: Tekton cut it short at N bytes…", where N is that action's budget.
- Every step writes to the same file, and a plain `>` replaces whatever an earlier step wrote — the last write wins. To build the object across steps, have the first step write it and later steps merge into it:

  ```bash
  # first step
  jq -n --arg id "$DB_INSTANCE_ID" '{instance_id: $id}' > "$FACETS_RESULT_FILE"

  # a later step
  jq --arg v "$STATE" '. + {status: $v}' "$FACETS_RESULT_FILE" > /tmp/result.json \
    && mv /tmp/result.json "$FACETS_RESULT_FILE"
  ```

**Constraints:**

- `FACETS_RESULT_FILE` is reserved on every action, with `title` or without: a step that sets it in `env` fails validation. Adding `title` therefore never turns a working step into a rejected one.
- **Renaming a declared action starts a new result history.** Facets keys an action's result history on its `name` (the `facets.cloud/action-name` annotation), not on the Task, so after a rename the action's history starts empty under the new name, and the old history stays under the old name, where the renamed action no longer shows it. The `facets.yaml` `actions:` key has to be renamed with it. Changing only `title` keeps the history.
- Removing the Task result or the action-name annotation out of band shows as drift (`result_contract`), and the next apply restores them. Removing the title annotation shows as drift on `title`. Plumbing added out of band to the Task of an action without `title` shows as drift too, and the next apply removes it.

## Upgrading to 1.5.0

**An action without `title` — every action written for 1.4 — plans no change.** 1.5.0 renders its Task exactly as 1.4 did, and its `result_contract` is planned and read as null, so the plan equals the state: no `~ update in-place`. A later update made for another reason renders the Task just as 1.4 would have.

The one exception is a step that already sets an `env` variable named `FACETS_RESULT_FILE`. The name is now reserved on every action, with `title` or without, so such a module fails validation ("Reserved environment variable") until it renames the variable.

An action gets the plumbing only when its module sets `title` (and a snake_case `name`), as one in-place update of the same Task. An environment that applied a 1.5.0 pre-release, which put the plumbing on every Task, plans one in-place update per action without `title` that drops it again.

**Release order:** deploy the control plane that reads the result contract (control-plane #3464) first, then publish provider 1.5.0 and make sure it reaches the provider mirror the Terraform runners install from, and only then release the raptor that makes a module declaring `actions:` require `facets >= 1.5.0` (raptor #733).

**Selective releases and the saved lock.** A selective release starts from the environment's saved `.terraform.lock.hcl`. When that lock still pins a 1.4.x `facets` provider and the module requires `facets >= 1.5.0`, the release pipeline falls back from the saved lock and installs 1.5.0, so the release succeeds (tested on a live control plane). A selective release of a module without a `>= 1.5.0` pin keeps the saved 1.4.x lock until the next full release, which is harmless for actions without `title`. A module that sets `title` but pins `facets` below 1.5.0 fails with `Unsupported argument "title"` instead; `raptor module validate` (raptor #733) rejects that pin before upload.

**Rolling back to 1.4.0** is a no-op for an action without `title` that 1.4 created, as long as its `name`, `facets_resource_name` and `facets_environment.unique_name` have not changed since. An action created on 1.5.0, or one that changed any of those three on 1.5.0, has a Task name 1.4 cannot work out: 1.4 derives the name again on every update and ignores `task_name` in state. It still refreshes and destroys such an action, but its next update fails with `failed to get current resource … not found` until the provider is back on 1.5.0. A module with a titled action fails on 1.4 with `Unsupported argument "title"`, so roll back the module too.

## Why no StepAction

The per-cloud resources prepend a StepAction that injects credentials. That approach cannot be made cloud-agnostic:

- Tekton rejects `env` on a step carrying a `ref` — *"env cannot be used with Ref"*.
- `StepActionSpec` has no `envFrom` field at all, so a Secret's keys cannot be injected wholesale.

Together those mean a StepAction can only carry credentials whose names the provider already knows, which is the per-cloud coupling this resource removes. Dropping it also leaves one object to manage instead of two — no create-rollback, no two-object drift detection, no partial-failure states.

## Argument reference

### Required

- `name` — the action's name. With `title` set it must be snake_case and is the action's identifier; see [Name and title](#name-and-title).
- `facets_resource_name` — resource name from the blueprint.
- `facets_environment` — object with `unique_name`.
- `facets_resource` — object with `kind`.
- `steps` — list of steps; each needs `name`, `image` and `script`.

### Optional

- `title` — what Facets shows. Setting it makes `name` an identifier that must be snake_case, and gives the Task the result plumbing. Required to return a result. Without it the Task is exactly what 1.4 rendered. See [Name and title](#name-and-title).
- `description` — what the action does.
- `cloud_action` — whether the action mutates cloud infrastructure. Sets the `cloud_action` label, which decides whether Facets requires `RUN_CLOUD_ACTION` rather than `RUN_ACTION`. **Set it `true` for anything changing state outside the cluster**; the default of `false` grants the weaker permission.
- `namespace` — defaults to `tekton-pipelines`. Changing it forces replacement.
- `labels` — extra labels, merged with the generated ones, which win on conflict. Keys and values are sanitized to what Kubernetes accepts; see [Label sanitization](#label-sanitization). `facets.cloud/release-type` is reserved for [`facets_scale_actions`](scale_actions.md) and rejected at plan time.
- `params` — list of `{ name, type }`; type is `string`, `array` or `object`.

### Optional step arguments

- `env` — non-sensitive variables as `name => value`, emitted in sorted key order. **These appear verbatim in the Task**, so never put a credential here.
- `resources` — `{ requests, limits }` compute maps.

## Attribute reference

- `id` — `<namespace>/<task_name>`.
- `task_name` — Task name, chosen when the action is created and never changed afterwards. See [Task naming](#task-naming).
- `credentials_secret` — name of the Secret the provider maintains for this action, `facets-action-creds-<task_name>`. The name only; never the values.
- `result_contract` — the result plumbing on the Task. Planned as `v1` when `title` is set, null when it is not, unknown while `title` is unknown; read as `v1` (all of it), null (none) or `""` (part). See [Returning a result](#returning-a-result).

## Label sanitization

Generated labels — `display_name`, `resource_name`, `resource_kind`, `environment_unique_name`, `cluster_id` — carry human-authored strings from a blueprint, and Kubernetes rejects most of what people type. An action called `Stop Database` used to fail the entire apply with `metadata.labels: Invalid value`. Values are now coerced to at most 63 characters of `[A-Za-z0-9._-]`, beginning and ending alphanumeric; user-supplied label keys and values are coerced too.

Two properties are worth relying on:

**A value Kubernetes already accepts is returned untouched.** Sanitization only transforms input that would otherwise fail. This matters because the same code runs for `facets_tekton_action_aws` and `facets_tekton_action_kubernetes`, so every action that works today keeps the identical label — no in-place Task update, and nothing that resolves an action by `display_name` starts missing. `restart--db` stays `restart--db`.

**Distinct names never collapse onto one label.** A value that strips to nothing — a name in a non-Latin script, or pure punctuation — or one exceeding 63 characters falls back to a digest suffix rather than to `""` or a bare truncation.

The transformation is lossy, so the label is not a way to recover the original name. `name` is deliberately not reconstructed from it on import for that reason.

## Import

```bash
terraform import facets_actions.example <task-name>
terraform import facets_actions.example tekton-pipelines/<task-name>
```

Import is partial; `title` and `result_contract` are read back from the Task. `name` is imported from the `facets.cloud/action-name` annotation, which the Task of every action with a `title` carries; the Task of an action without one, like any Task rendered by an earlier version, lacks it, and then `name` is left to be supplied. It is deliberately never reconstructed from the `display_name` label: that label is sanitized for Kubernetes and cannot round-trip a name containing a space or any other rejected character, and importing a silently wrong value is worse than leaving it to be supplied.

## Notes

- **The credentials Secret belongs to one action.** It is named after the action's Task (`facets-action-creds-<task_name>`), holds only what that action's module supplied, and is deleted with the action. Nothing is shared across an environment.
- **One credential set per action.** Actions in a single environment can use different accounts, each from its own module's `cloud_account`. Under source 2 (the provider's environment) every action in a runner environment sees the same `FACETS_ACTION_CRED_*` variables, so two accounts cannot come from one runner environment that way.
