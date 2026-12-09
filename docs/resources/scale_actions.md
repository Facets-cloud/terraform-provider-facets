# facets_scale_actions

Manages a paired scale-down and scale-up for a Facets resource: two Tekton Tasks that the control plane runs itself, unattended, during `SCALE_DOWN` and `SCALE_UP` releases of a CRD-driven environment.

## How it works

The resource creates two Tekton **Tasks** in the `tekton-pipelines` namespace (or one you choose). The control plane finds them by two labels:

| Label | Value |
|---|---|
| `cluster_id` | the environment's cluster, as on every action |
| `facets.cloud/release-type` | `scale-down` or `scale-up` |

`facets.cloud/release-type` is **reserved**: only this resource sets it. `facets_actions` and `facets_tekton_action_kubernetes` reject it in `labels` at plan time (`facets_tekton_action_aws` has no `labels`), because the control plane runs every Task carrying it.

Both `scale_down` and `scale_up` are required, so a module cannot ship a scale-down without the scale-up that undoes it. The provider also orders its writes so that no failure leaves a scale-down Task without its scale-up: it creates and updates the scale-up first, and deletes the scale-down first, then the scale-up, then the credentials Secret, stopping at the first failure so a retry picks up where it left off.

Everything else works as in [`facets_actions`](actions.md): the same step schema, the same generated labels, the same `cloud_action` semantics, and the same credentials mechanism. One credentials Secret, `facets-scale-creds-<hash>`, is shared by both Tasks and deleted with them.

## Writing the steps

- **Scale-down must record whatever scale-up needs to restore.** Nothing is passed between the two runs, so store it on the workload itself — for example the previous replica count in an annotation — and have scale-up read it back.
- **Both must be idempotent.** A failed scale is retried by re-running every Task, including those that already succeeded. A scale-down run twice must not overwrite what the first run recorded, and a scale-up may run against something that was never scaled down.
- **No kubeconfig or cloud login is injected.** Steps run with the Tekton pod's service account. Anything else comes from `credentials`, supplied by the module, exactly as for `facets_actions`.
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
- `credentials` — sensitive map, written to the shared Secret and attached to every step with `envFrom`. Same sources, precedence and state caveat as [`facets_actions`](actions.md#supplying-credentials).

## Attribute reference

- `id` — `<namespace>/<scale_down_task_name>/<scale_up_task_name>`.
- `scale_down_task_name` — a hash of `facets_resource_name`, the environment and `<name>-scale-down`.
- `scale_up_task_name` — a hash of `facets_resource_name`, the environment and `<name>-scale-up`.
- `credentials_secret` — name of the Secret shared by both Tasks. The name only; never the values.

## Drift

If either Task is missing from the cluster, the pair is removed from state with a warning naming the missing Task, and the next apply creates it again, adopting the half that survived. Until that apply, the surviving Task can still be run by a scale release. Any error other than NotFound keeps state and is reported.

## Import

```bash
terraform import facets_scale_actions.example tekton-pipelines/<scale-down-task>/<scale-up-task>
terraform import facets_scale_actions.example <scale-down-task>/<scale-up-task>
```

Import checks each Task's `facets.cloud/release-type` label and that both Tasks carry the same `resource_name` and `environment_unique_name`, so a swapped ID or two halves of different pairs are rejected. As with `facets_actions` the import is partial: `name`, `facets_resource_name`, `facets_environment`, `facets_resource`, `scale_down` and `scale_up` must come from configuration, because the Tasks hold only hashed or sanitized copies of them. The credentials Secret is tracked from the next apply.
