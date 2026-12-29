# facets_scale_actions

Manages a paired scale-down and scale-up for a Facets resource: two Tekton Tasks that the control plane runs itself, unattended, during `SCALE_DOWN` and `SCALE_UP` releases of a CRD-driven environment.

## How it works

The resource creates two Tekton **Tasks** in the `tekton-pipelines` namespace (or one you choose). The control plane finds them by two labels:

| Label | Value |
|---|---|
| `cluster_id` | the environment's cluster, from the `CLUSTER_ID` environment variable, as on every action |
| `facets.cloud/release-type` | `scale-down` or `scale-up` |

**`CLUSTER_ID` must be set** wherever the provider creates or updates the Tasks. Other actions fall back to `cluster_id=na` without it, but a scale Task labelled `na` is never selected, so a scale release would silently do nothing; this resource fails the apply instead. Plan and validate do not need it.

`facets.cloud/release-type` is **reserved**: only this resource sets it. `facets_actions` and `facets_tekton_action_kubernetes` reject it in `labels` at plan time (`facets_tekton_action_aws` has no `labels`), because the control plane runs every Task carrying it.

Both `scale_down` and `scale_up` are required, so a module cannot ship a scale-down without the scale-up that undoes it. The provider also orders its writes so that no failure leaves a scale-down Task without its scale-up: it creates and updates the scale-up first, and deletes the scale-down first, then the scale-up, then the credentials Secret, stopping at the first failure so a retry picks up where it left off.

Everything else works as in [`facets_actions`](actions.md): the same step schema, the same generated labels, the same `cloud_action` semantics, and the same [identity tokens](actions.md#identity-tokens), so steps [call a cloud without a key](actions.md#calling-a-cloud-without-a-key) in the same way.

If `credentials` are supplied, one Secret, `facets-action-creds-scale-<hash>` (the `facets-action-creds-` prefix is the only Secret name release pods may write), is shared by both Tasks and deleted with them. It is also deleted when an update resolves no credentials, so old ones do not linger, and when a failed create leaves no Task behind that uses it.

## Writing the steps

- **Scale-down must record whatever scale-up needs to restore.** Nothing is passed between the two runs, so store it on the workload itself — for example the previous replica count in an annotation — and have scale-up read it back.
- **Both must be idempotent.** A failed scale is retried by re-running every Task, including those that already succeeded. A scale-down run twice must not overwrite what the first run recorded, and a scale-up may run against something that was never scaled down.
- **No kubeconfig or cloud login is injected.** Steps run with the Tekton pod's service account. For AWS, GCP or Azure, exchange the mounted identity token [as in `facets_actions`](actions.md#calling-a-cloud-without-a-key).
- **There are no params.** The control plane passes none; put fixed values in each step's `env`.

## Example

```hcl
resource "facets_scale_actions" "deployment" {
  name = "deployment"

  facets_resource_name = var.instance_name
  facets_environment   = { unique_name = var.environment.unique_name }
  facets_resource      = { kind = "service" }

  scale_down = {
    name = "Scale down deployment"
    steps = [{
      name   = "scale-down"
      image  = "bitnami/kubectl:1.31"
      env    = { NAMESPACE = var.namespace, DEPLOYMENT = local.deployment_name }
      script = <<-EOT
        #!/bin/bash
        set -euo pipefail
        CURRENT=$(kubectl get deployment "$DEPLOYMENT" -n "$NAMESPACE" -o jsonpath='{.spec.replicas}')
        [ "$CURRENT" = "0" ] && exit 0
        kubectl annotate deployment "$DEPLOYMENT" -n "$NAMESPACE" --overwrite \
          facets.cloud/replicas-before-scale-down="$CURRENT"
        kubectl scale deployment "$DEPLOYMENT" -n "$NAMESPACE" --replicas=0
      EOT
    }]
  }

  scale_up = {
    name = "Scale up deployment"
    steps = [{
      name   = "scale-up"
      image  = "bitnami/kubectl:1.31"
      env    = { NAMESPACE = var.namespace, DEPLOYMENT = local.deployment_name }
      script = <<-EOT
        #!/bin/bash
        set -euo pipefail
        PREVIOUS=$(kubectl get deployment "$DEPLOYMENT" -n "$NAMESPACE" \
          -o jsonpath='{.metadata.annotations.facets\.cloud/replicas-before-scale-down}')
        [ -z "$PREVIOUS" ] && exit 0
        kubectl scale deployment "$DEPLOYMENT" -n "$NAMESPACE" --replicas="$PREVIOUS"
        kubectl annotate deployment "$DEPLOYMENT" -n "$NAMESPACE" facets.cloud/replicas-before-scale-down-
      EOT
    }]
  }
}
```

A full example is in [`examples/scale-actions`](../../examples/scale-actions).

## Argument reference

### Required

- `name` — identifies this pair within the Facets resource, e.g. `deployment`. A module may declare several (a deployment and a statefulset). The Task names derive from it, so **changing it replaces both Tasks**.
- `facets_resource_name` — resource name from the blueprint. Changing it replaces both Tasks.
- `facets_environment` — object with `unique_name`. Changing it replaces both Tasks.
- `facets_resource` — object with `kind`.
- `scale_down` — the scale-down Task:
  - `name` (Required) — display name, written to the `display_name` label. Changing it updates the Task in place.
  - `description` (Optional)
  - `steps` (Required) — the same step schema as `facets_actions`: `name`, `image`, `script`, optional `env` and `resources`.
- `scale_up` — the scale-up Task, same shape as `scale_down`.

### Optional

- `description` — description of the pair, used for a Task whose block sets none.
- `namespace` — defaults to `tekton-pipelines`. Changing it forces replacement.
- `cloud_action` — defaults to `false`. Sets the `cloud_action` label on both Tasks, as on `facets_actions`.
- `labels` — extra labels for both Tasks, merged with the generated ones, which win on conflict. Sanitized as on `facets_actions`. `facets.cloud/release-type` is rejected.
- `credentials` — sensitive map, written to the shared Secret and attached to every step with `envFrom`. **Not recommended for cloud keys**; same sources, precedence and state caveat as [`facets_actions`](actions.md#legacy-stored-keys-not-recommended).
- `extra_audiences` — list of `{ audience, token_path }`, additional identity tokens for targets such as Azure. See [Identity tokens](actions.md#identity-tokens).

## Attribute reference

- `id` — `<namespace>/<scale_down_task_name>/<scale_up_task_name>`.
- `scale_down_task_name` — `scale-down-` followed by a hash of `facets_resource_name`, the environment and `<name>-scale-down`.
- `scale_up_task_name` — `scale-up-` followed by a hash of `facets_resource_name`, the environment and `<name>-scale-up`.

The prefix keeps them apart from `facets_actions` Task names, which are the bare hash: an action whose display name is `<name>-scale-down` on the same resource and environment would otherwise get the same Task.
- `credentials_secret` — name of the Secret shared by both Tasks. The name only; never the values.
- `token_mounts` — identity tokens mounted on every step of both Tasks, as token path => audience. Holds no token.

## Drift

If either Task is missing from the cluster, or no longer carries the expected `facets.cloud/release-type` label (or, when `CLUSTER_ID` is set, the expected `cluster_id`), the pair is removed from state with a warning naming the Task, and the next apply writes it again, adopting what is left. Until that apply, a scale release may run only part of the pair, or none of it. Any error other than NotFound keeps state and is reported.

## Import

```bash
terraform import facets_scale_actions.example tekton-pipelines/<scale-down-task>/<scale-up-task>
terraform import facets_scale_actions.example <scale-down-task>/<scale-up-task>
```

Import checks each Task's `facets.cloud/release-type` label and that both Tasks carry the same `resource_name` and `environment_unique_name`, so a swapped ID or two halves of different pairs are rejected. As with `facets_actions` the import is partial: `name`, `facets_resource_name`, `facets_environment`, `facets_resource`, `scale_down` and `scale_up` must come from configuration, because the Tasks hold only hashed or sanitized copies of them. The credentials Secret is tracked from the next apply.
