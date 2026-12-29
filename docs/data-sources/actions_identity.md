# facets_actions_identity (Data Source)

The OIDC identity that Facets actions run as. A module builds its own cloud's trust from these values, so an action can call that cloud without a stored key.

It takes no arguments and creates nothing. The values are the same for every cloud.

> [!IMPORTANT]
> Every action of the control plane, in every environment, has the same `subject`. A role that trusts it can be used by all of them, so grant only what the action needs.

## Requirements

- The control plane sets `FACETS_ACTIONS_SA_NAME` and `FACETS_ACTIONS_NAMESPACE` on the release. Without them the data source fails; it never falls back to a shared service account.
- The cloud account already has the GCP workload identity pool provider or AWS IAM OIDC provider for `issuer`, accepting `audience`. It is created once, when the account is linked. Modules must not create it, and the data source does not check that it exists.

## Example

```hcl
data "facets_actions_identity" "this" {}

locals {
  id = data.facets_actions_identity.this

  # GCP. local.gcp_config is the account's decoded external_account JSON.
  pool_path = regex("^//(.*)/providers/", local.gcp_config.audience)[0]
  principal = "principal://${local.pool_path}/subject/${local.id.subject}"

  # AWS
  issuer_host = trimprefix(local.id.issuer, "https://")
  aws_trust = {
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRoleWithWebIdentity"
      Principal = { Federated = "arn:aws:iam::${local.account_id}:oidc-provider/${local.issuer_host}" }
      Condition = { StringEquals = {
        "${local.issuer_host}:sub" = local.id.subject
        "${local.issuer_host}:aud" = local.id.audience
      } }
    }]
  }
}
```

A complete module for each is in [`examples/actions/keyless`](../../examples/actions/keyless).

Azure needs a token with its own audience, requested through [`extra_audiences`](../resources/actions.md#identity-tokens):

```hcl
resource "azurerm_federated_identity_credential" "action" {
  name                = "facets-action"
  resource_group_name = local.resource_group
  parent_id           = local.identity_id
  issuer              = data.facets_actions_identity.this.issuer
  subject             = data.facets_actions_identity.this.subject
  audience            = ["api://AzureADTokenExchange"]
}
```

## Attribute reference

- `issuer` — token issuer (`iss`) of the control plane's cluster.
- `subject` — token subject (`sub`), `system:serviceaccount:<namespace>:<name>`.
- `audience` — audience (`aud`) of the token at `token_path`: `facets-actions`.
- `token_path` — path of the token file in every step of `facets_actions` and `facets_scale_actions`.
- `jwks_uri` — public URL of the issuer's signing keys. Null when the issuer is not public.
- `aws_role_arn` — AWS role the actions service account holds, from `FACETS_ACTIONS_AWS_ROLE_ARN`. Null unless the control plane runs on AWS and publishes one.

## Issuer check

The issuer is read from the cluster and compared with the discovery document at its public URL.

| Result | Outcome |
|---|---|
| The public document names a different issuer | Error |
| The issuer is known to be shared by several clusters | Error: another cluster could issue a token with the same `subject` |
| The document or its keys cannot be read, or are private | Warning, `jwks_uri` is null. AWS and Azure will not work; GCP works only if the keys are uploaded to the pool provider |

The check runs from the release pod, so an internal name that resolves only there can pass as public.
