# An action that returns a result. The result schema lives here, in Terraform,
# as `result_schema`. Facets identifies the action by its `name`; renaming it
# starts a new result history. Only `facets_actions` supports results.
#
# With `result_schema` set every step receives FACETS_RESULT_FILE. Write exactly
# one JSON object to it -- matching the schema, under roughly 3.5 KB -- and
# Tekton captures it as the `facets_result` Task result for Facets to validate.
# Steps share the file: a later step's `>` replaces an earlier step's output, so
# a later step should merge instead:
#   jq --arg v "$V" '. + {key: $v}' "$FACETS_RESULT_FILE" > /tmp/result.json
#   mv /tmp/result.json "$FACETS_RESULT_FILE"

terraform {
  required_providers {
    facets = {
      source  = "Facets-cloud/facets"
      version = "~> 1.3"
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

# One schema shared by every action reporting on this instance. A schema file
# works as well: file("${path.module}/schemas/db_status.json").
locals {
  db_status_schema = jsonencode({
    type     = "object"
    required = ["instance_id", "status"]
    properties = {
      instance_id = { type = "string" }
      status      = { type = "string" }
    }
  })
}

# Cloud-agnostic resource: reports an RDS instance's status.
resource "facets_actions" "db_status" {
  name          = "Database Status"
  description   = "Reports the RDS instance status"
  result_schema = local.db_status_schema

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
