# An action that returns a result (provider >= 1.5.0).
#
# The schema does not live here. The module declares the action in facets.yaml,
# under the action's name, with a registered output type:
#
#   actions:
#     db_status:
#       output_type: '@outputs/db_status'
#
# and Facets validates the result against that output type's attributes,
# strictly: an extra key, a missing key, a wrong type or no result at all
# fails the run.
#
# For that, the action needs a title (what Facets shows) and a snake_case name
# (its identifier, and its key in facets.yaml actions:). The title is also what
# switches the result plumbing on: only the Task of an action with a title gets
# FACETS_RESULT_FILE and the facets_result Task result. An action without one is
# rendered exactly as provider 1.4 rendered it, returns nothing, and plans no
# change on upgrade.
#
# Every step of an action with a title receives FACETS_RESULT_FILE. Write exactly one JSON object to it
# (the attributes object, about 1 KB at most: Kubernetes splits 12 KiB per pod
# across every container, so the budget shrinks with each step), and Tekton
# captures it as the `facets_result` Task result. Steps share the file: a
# later step's `>` replaces an earlier step's output, so a later step should
# merge instead:
#   jq --arg v "$V" '. + {key: $v}' "$FACETS_RESULT_FILE" > /tmp/result.json
#   mv /tmp/result.json "$FACETS_RESULT_FILE"

terraform {
  required_providers {
    facets = {
      source  = "Facets-cloud/facets"
      version = "~> 1.5"
    }
  }
}

provider "facets" {}

variable "environment_unique_name" {
  type        = string
  description = "Unique name of the Facets environment"
}

variable "instance_name" {
  type        = string
  description = "Blueprint resource name the actions attach to"
}

variable "db_instance_id" {
  type        = string
  description = "RDS instance identifier"
}

# Cloud-agnostic resource: reports an RDS instance's status.
resource "facets_actions" "db_status" {
  name        = "db_status"
  title       = "Database Status"
  description = "Reports the RDS instance status"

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
      jq -n --arg id "$DB_INSTANCE_ID" --arg state "$STATE" \
        '{instance_id: $id, status: $state}' > "$FACETS_RESULT_FILE"
    EOT
  }]
}
