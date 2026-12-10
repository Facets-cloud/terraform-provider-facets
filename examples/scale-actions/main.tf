# A paired scale-down / scale-up for one Deployment. The control plane runs these
# itself during SCALE_DOWN and SCALE_UP releases of a CRD-driven environment.
#
# Scale-down records the replica count on the Deployment before zeroing it, and
# scale-up reads it back: nothing is passed between the two runs. Both are safe
# to re-run, since a failed scale is retried by running every Task again.

terraform {
  required_providers {
    facets = {
      source  = "Facets-cloud/facets"
      version = "~> 1.3"
    }
  }
}

provider "facets" {}

resource "facets_scale_actions" "deployment" {
  name        = "deployment"
  description = "Scales ${var.deployment_name} to zero and back"

  facets_resource_name = var.instance_name
  facets_environment   = { unique_name = var.environment_unique_name }
  facets_resource      = { kind = "service" }

  scale_down = {
    name = "Scale down deployment"
    steps = [{
      name  = "scale-down"
      image = "bitnami/kubectl:1.31"
      env = {
        NAMESPACE  = var.namespace
        DEPLOYMENT = var.deployment_name
      }
      script = <<-EOT
        #!/bin/bash
        set -euo pipefail
        CURRENT=$(kubectl get deployment "$DEPLOYMENT" -n "$NAMESPACE" -o jsonpath='{.spec.replicas}')
        # Already down: keep the count recorded by the first run.
        [ "$CURRENT" = "0" ] && { echo "Already scaled down"; exit 0; }
        kubectl annotate deployment "$DEPLOYMENT" -n "$NAMESPACE" --overwrite \
          facets.cloud/replicas-before-scale-down="$CURRENT"
        kubectl scale deployment "$DEPLOYMENT" -n "$NAMESPACE" --replicas=0
      EOT
    }]
  }

  scale_up = {
    name = "Scale up deployment"
    steps = [{
      name  = "scale-up"
      image = "bitnami/kubectl:1.31"
      env = {
        NAMESPACE  = var.namespace
        DEPLOYMENT = var.deployment_name
      }
      script = <<-EOT
        #!/bin/bash
        set -euo pipefail
        PREVIOUS=$(kubectl get deployment "$DEPLOYMENT" -n "$NAMESPACE" \
          -o jsonpath='{.metadata.annotations.facets\.cloud/replicas-before-scale-down}')
        # Never scaled down: nothing to restore.
        [ -z "$PREVIOUS" ] && { echo "Nothing recorded"; exit 0; }
        kubectl scale deployment "$DEPLOYMENT" -n "$NAMESPACE" --replicas="$PREVIOUS"
        kubectl annotate deployment "$DEPLOYMENT" -n "$NAMESPACE" \
          facets.cloud/replicas-before-scale-down-
      EOT
    }]
  }
}

output "scale_down_task_name" {
  value = facets_scale_actions.deployment.scale_down_task_name
}

output "scale_up_task_name" {
  value = facets_scale_actions.deployment.scale_up_task_name
}
