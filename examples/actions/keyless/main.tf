# Actions that call a cloud without a stored key. The module trusts the actions
# identity in its own cloud account, and the step exchanges the mounted token.
#
# The account link must already have created the GCP pool provider or the AWS
# IAM OIDC provider, accepting the audience "facets-actions".

terraform {
  required_providers {
    facets = {
      source = "Facets-cloud/facets"
    }
    aws = {
      source = "hashicorp/aws"
    }
    google = {
      source = "hashicorp/google"
    }
  }
}

data "facets_actions_identity" "this" {}

locals {
  id          = data.facets_actions_identity.this
  environment = { unique_name = var.environment_unique_name }

  issuer_host = trimprefix(local.id.issuer, "https://")

  gcp_audience = jsondecode(var.gcp_credential_config).audience
  pool_path    = regex("^//(.*)/providers/", local.gcp_audience)[0]
  principal    = "principal://${local.pool_path}/subject/${local.id.subject}"
}

# --- AWS --------------------------------------------------------------------

resource "aws_iam_role" "stop_rds" {
  name = "facets-action-stop-${var.db_instance_id}"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRoleWithWebIdentity"
      Principal = { Federated = "arn:aws:iam::${var.aws_account_id}:oidc-provider/${local.issuer_host}" }
      Condition = { StringEquals = {
        "${local.issuer_host}:sub" = local.id.subject
        "${local.issuer_host}:aud" = local.id.audience
      } }
    }]
  })
}

resource "aws_iam_role_policy" "stop_rds" {
  role = aws_iam_role.stop_rds.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = "rds:StopDBInstance"
      Resource = "arn:aws:rds:${var.aws_region}:${var.aws_account_id}:db:${var.db_instance_id}"
    }]
  })
}

resource "facets_actions" "stop_rds" {
  name                 = "Stop Database"
  cloud_action         = true
  facets_resource_name = var.instance_name
  facets_environment   = local.environment
  facets_resource      = { kind = "postgres" }

  steps = [{
    name  = "stop"
    image = "amazon/aws-cli:2.31.9"
    env = {
      AWS_REGION                  = var.aws_region
      AWS_ROLE_ARN                = aws_iam_role.stop_rds.arn
      AWS_WEB_IDENTITY_TOKEN_FILE = local.id.token_path
      DB_INSTANCE_ID              = var.db_instance_id
    }
    script = <<-EOT
      #!/bin/bash
      set -e
      aws rds stop-db-instance --db-instance-identifier "$DB_INSTANCE_ID"
    EOT
  }]
}

# --- GCP --------------------------------------------------------------------

resource "google_storage_bucket_iam_member" "action" {
  bucket = var.bucket
  role   = "roles/storage.objectViewer"
  member = local.principal
}

resource "facets_actions" "list_bucket" {
  name                 = "List Backups"
  facets_resource_name = var.instance_name
  facets_environment   = local.environment
  facets_resource      = { kind = "bucket" }

  steps = [{
    name  = "list"
    image = "google/cloud-sdk:slim"
    env = {
      BUCKET = var.bucket
      # Holds no secret: it says where the token is and where to exchange it.
      GCP_CREDENTIAL_CONFIG = jsonencode({
        type               = "external_account"
        audience           = local.gcp_audience
        subject_token_type = "urn:ietf:params:oauth:token-type:jwt"
        token_url          = "https://sts.googleapis.com/v1/token"
        credential_source  = { file = local.id.token_path }
      })
    }
    script = <<-EOT
      #!/bin/bash
      set -e
      printf '%s' "$GCP_CREDENTIAL_CONFIG" > /tmp/gcp.json
      export CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE=/tmp/gcp.json
      gcloud storage ls "gs://$BUCKET"
    EOT
  }]
}
