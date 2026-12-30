# facets_actions

Manages a Tekton Task for a Facets action, for any cloud or none.

## How it works

The resource creates a single Tekton **Task** in the `tekton-pipelines` namespace (or one you choose). There is no StepAction — see [Why no StepAction](#why-no-stepaction).

An action that calls AWS, GCP or Azure needs no stored key. Kubernetes gives every step a short-lived identity token, the module makes its cloud trust that identity, and the script exchanges the token for temporary cloud credentials.

```
facets_actions_identity  ──►  module creates the trust in its cloud
token file in the step   ──►  cloud's token service  ──►  temporary credentials
```

An action that only calls the Kubernetes API of the control plane's own cluster needs none of this: it uses the Task's service account.

## Calling a cloud without a key

Before a module can do this:

- The control plane must publish the actions identity, and the cloud must be able to verify it. See the [requirements](../data-sources/actions_identity.md#requirements).
- For AWS and GCP, the linked cloud account must already trust the control plane's token issuer. This is set up once per account, not by the module.

The module then does three things:

1. Reads [`facets_actions_identity`](../data-sources/actions_identity.md).
2. Creates the trust in its own cloud, limited to what this action needs.
3. Points the step at the token file.

A complete module for all three clouds is in [`examples/actions/keyless`](../../examples/actions/keyless).

### AWS

Create a role whose trust policy accepts the identity ([policy](../data-sources/actions_identity.md#aws)), then set two variables. The AWS CLI and SDKs do the exchange themselves.

```hcl
data "facets_actions_identity" "this" {}

resource "facets_actions" "stop_database" {
  name         = "Stop Database"
  description  = "Stops the database to save compute cost outside business hours"
  cloud_action = true

  facets_resource_name = var.instance_name
  facets_environment   = { unique_name = var.environment.unique_name }
  facets_resource      = { kind = "postgres" }

  steps = [{
    name  = "stop"
    image = "amazon/aws-cli:2.31.9"

    env = {
      AWS_REGION                  = local.region
      AWS_ROLE_ARN                = aws_iam_role.stop_database.arn
      AWS_WEB_IDENTITY_TOKEN_FILE = data.facets_actions_identity.this.token_path
      DB_INSTANCE_ID              = local.db_instance_id
    }

    script = <<-EOT
      #!/bin/bash
      set -e
      aws rds stop-db-instance --db-instance-identifier "$DB_INSTANCE_ID"
    EOT
  }]
}
```

### GCP

Grant the identity's principal a role ([principal](../data-sources/actions_identity.md#gcp)). The step needs a credential config: a JSON file that says where the token is and where to exchange it. It holds no secret, so it can go in `env`. The script writes it to a file, because the provider passes values as environment variables only.

```hcl
env = {
  GCP_CREDENTIAL_CONFIG = jsonencode({
    type               = "external_account"
    audience           = local.gcp_audience # the pool provider, from the account's own config
    subject_token_type = "urn:ietf:params:oauth:token-type:jwt"
    token_url          = "https://sts.googleapis.com/v1/token"
    credential_source  = { file = data.facets_actions_identity.this.token_path }
  })
}

script = <<-EOT
  #!/bin/bash
  set -e
  printf '%s' "$GCP_CREDENTIAL_CONFIG" > /tmp/gcp.json
  export CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE=/tmp/gcp.json # gcloud
  export GOOGLE_APPLICATION_CREDENTIALS=/tmp/gcp.json         # client libraries
  gcloud storage ls "gs://$BUCKET"
EOT
```

If the account's pool accepts only the audience `facets-gcp-wif`, use `/var/run/secrets/facets/gcp/token` as the file instead.

### Azure

Azure accepts only its own audience, so request that token with `extra_audiences`. Create a user-assigned identity with a federated credential for the actions identity ([credential](../data-sources/actions_identity.md#azure)), and grant it a role.

```hcl
extra_audiences = [{
  audience   = "api://AzureADTokenExchange"
  token_path = "/var/run/secrets/facets/azure/token"
}]
```

In the step:

```hcl
env = {
  AZURE_CLIENT_ID            = azurerm_user_assigned_identity.action.client_id
  AZURE_TENANT_ID            = azurerm_user_assigned_identity.action.tenant_id
  AZURE_FEDERATED_TOKEN_FILE = "/var/run/secrets/facets/azure/token"
}

script = <<-EOT
  #!/bin/bash
  set -e
  az login --service-principal     --username "$AZURE_CLIENT_ID"     --tenant "$AZURE_TENANT_ID"     --federated-token "$(cat "$AZURE_FEDERATED_TOKEN_FILE")"     --output none
  az postgres flexible-server stop --resource-group "$RESOURCE_GROUP" --name "$SERVER_NAME"
EOT
```

The Azure SDKs read the same three variables themselves; only the `az` CLI needs the login command.

## Identity tokens

Every step can read these tokens for the Task's service account. Each is valid for one hour and refreshed by Kubernetes.

| Path | Audience | For |
|---|---|---|
| `/var/run/secrets/facets/actions/token` | `facets-actions` | AWS and GCP. Read the path and audience from [`facets_actions_identity`](../data-sources/actions_identity.md) instead of hard-coding them |
| `/var/run/secrets/facets/gcp/token` | `facets-gcp-wif` | GCP pools and credential configs that are already linked |
| Set by `extra_audiences` | Set by `extra_audiences` | Targets that need another audience, such as Azure |

Each `token_path` in `extra_audiences` must be in its own directory under `/var/run/secrets/`. Directories the provider or the cluster already uses are rejected.

Actions deployed by an earlier provider version show an in-place update on the next plan and gain the tokens when it is applied.

## Why no StepAction

The per-cloud resources prepend a StepAction that injects credentials. That approach cannot be made cloud-agnostic:

- Tekton rejects `env` on a step carrying a `ref` — *"env cannot be used with Ref"*.
- `StepActionSpec` has no `envFrom` field at all, so a Secret's keys cannot be injected wholesale.

Together those mean a StepAction can only carry credentials whose names the provider already knows, which is the per-cloud coupling this resource removes. Dropping it also leaves one object to manage instead of two — no create-rollback, no two-object drift detection, no partial-failure states.

## Argument reference

### Required

- `name` — display name of the action.
- `facets_resource_name` — resource name from the blueprint.
- `facets_environment` — object with `unique_name`.
- `facets_resource` — object with `kind`.
- `steps` — list of steps; each needs `name`, `image` and `script`.

### Optional

- `description` — what the action does.
- `cloud_action` — whether the action mutates cloud infrastructure. Sets the `cloud_action` label, which decides whether Facets requires `RUN_CLOUD_ACTION` rather than `RUN_ACTION`. **Set it `true` for anything changing state outside the cluster**; the default of `false` grants the weaker permission.
- `namespace` — defaults to `tekton-pipelines`. Changing it forces replacement.
- `labels` — extra labels, merged with the generated ones, which win on conflict. Keys and values are sanitized to what Kubernetes accepts; see [Label sanitization](#label-sanitization). `facets.cloud/release-type` is reserved for [`facets_scale_actions`](scale_actions.md) and rejected at plan time.
- `params` — list of `{ name, type }`; type is `string`, `array` or `object`.
- `credentials` — sensitive map of `name => value`, written to a Kubernetes Secret and attached to every step with `envFrom`. **Not recommended for cloud keys.** See [Legacy: stored keys](#legacy-stored-keys-not-recommended).
- `extra_audiences` — list of `{ audience, token_path }`, additional identity tokens for targets such as Azure. See [Identity tokens](#identity-tokens).

### Optional step arguments

- `env` — non-sensitive variables as `name => value`, emitted in sorted key order. **These appear verbatim in the Task**, so never put a credential here.
- `resources` — `{ requests, limits }` compute maps.

## Attribute reference

- `id` — `<namespace>/<task_name>`.
- `task_name` — generated Task name, a hash of resource name, environment and action name.
- `credentials_secret` — name of this action's credentials Secret, set even when no credentials are supplied and no Secret exists. The name only; never the values.
- `token_mounts` — identity tokens mounted on every step, as token path => audience. Holds no token.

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

Import is partial. `name` is deliberately not reconstructed from the `display_name` label: that label is sanitized for Kubernetes and cannot round-trip a name containing a space or any other rejected character, and importing a silently wrong value is worse than leaving it to be supplied.

## Legacy: stored keys (not recommended)

> [!WARNING]
> A stored key does not expire, sits in a Kubernetes Secret, and in most setups is also written to Terraform state. Do not use one for AWS, GCP or Azure when the control plane supports the [keyless path](#calling-a-cloud-without-a-key).

Still needed when the target has no way to accept an outside OIDC token (for example OVHcloud, UpCloud, DigitalOcean, Linode, Hetzner, Scaleway or Civo), or when the control plane does not publish the actions identity yet or its token issuer cannot be trusted. Use a key limited to what the action does.

Existing modules that pass keys keep working unchanged.

### Supplying a key

Two sources, in precedence order. If `credentials` is set, the environment is ignored.

| # | Source | In Terraform state |
|---|---|---|
| 1 | `credentials`, a map on the resource, set by the module | **Yes** |
| 2 | `FACETS_ACTION_CRED_*` in the provider's environment | No |

Either way the provider writes the values to a Kubernetes Secret, `facets-action-creds-<task_name>`, and attaches it to every step with `envFrom`, so each key arrives as an environment variable under its own name. The Task carries only a `secretRef`. The Secret belongs to this action alone and is deleted with it.

**From the module.** The module maps a secret from its own input, so nothing credential-shaped appears in the blueprint spec or the UI form:

```hcl
credentials = {
  UPCLOUD_TOKEN = var.inputs.cloud_account.attributes.token
}
```

Terraform writes resource attributes to state in plain text, and `sensitive = true` [only redacts CLI output](https://developer.hashicorp.com/terraform/language/state/sensitive-data).

**From the provider's environment.** Export any variable prefixed `FACETS_ACTION_CRED_` to the process running Terraform. The prefix is stripped:

```bash
FACETS_ACTION_CRED_UPCLOUD_TOKEN=...   →  UPCLOUD_TOKEN
```

Terraform never sees the value, so it stays out of state. Every action in the run receives every such variable, unless it sets `credentials`.

> [!IMPORTANT]
> A Facets control plane does not set these variables. They reach a release only through the cluster's Terraform run configuration (`additionalEnvVars`), which a control plane administrator sets. This source is unit-tested but has not been run against a live control plane.

Names must be valid C identifiers: letters, digits and underscore, not starting with a digit. Kubernetes silently skips any other name, so the provider rejects it at apply time.

### Rotating a key

The provider also compares the Secret with the supplied values during refresh and rewrites it when they differ. This is what picks up a rotated key from the environment, where no attribute changes. A key that is no longer supplied is removed from the Secret, as long as at least one other key remains. When no keys are left, the old Secret stays in the cluster until the action is deleted, so revoke the key at the cloud as well.
