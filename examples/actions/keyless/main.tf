# Actions that call a cloud without a stored key. The module trusts the actions
# identity in its own cloud account, and the step exchanges the mounted token.
#
# For AWS and GCP, the account link must already have created the IAM OIDC
# provider or the pool provider, accepting the audience "facets-actions". Azure
# needs no such setup: its trust is entirely in this module.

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
    azurerm = {
      source = "hashicorp/azurerm"
    }
  }
}

provider "azurerm" {
  features {}
}

data "facets_actions_identity" "this" {}

locals {
  id          = data.facets_actions_identity.this
  environment = { unique_name = var.environment_unique_name }

  issuer_host = trimprefix(local.id.issuer, "https://")

  gcp_audience = jsondecode(var.gcp_credential_config).audience
  pool_path    = regex("^//(.*)/providers/", local.gcp_audience)[0]
  principal    = "principal://${local.pool_path}/subject/${local.id.subject}"

  azure_audience   = "api://AzureADTokenExchange"
  azure_token_path = "/var/run/secrets/facets/azure/token"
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

# --- Azure ------------------------------------------------------------------

resource "azurerm_user_assigned_identity" "stop_postgres" {
  name                = "facets-action-stop-${var.azure_postgres_name}"
  resource_group_name = var.azure_resource_group
  location            = var.azure_location
}

resource "azurerm_federated_identity_credential" "stop_postgres" {
  name                      = "facets-actions"
  user_assigned_identity_id = azurerm_user_assigned_identity.stop_postgres.id
  issuer                    = local.id.issuer
  subject                   = local.id.subject
  audience                  = [local.azure_audience]
}

data "azurerm_postgresql_flexible_server" "this" {
  name                = var.azure_postgres_name
  resource_group_name = var.azure_resource_group
}

resource "azurerm_role_definition" "stop_postgres" {
  name  = "facets-action-stop-${var.azure_postgres_name}"
  scope = data.azurerm_postgresql_flexible_server.this.id
  permissions {
    actions = [
      "Microsoft.DBforPostgreSQL/flexibleServers/read",
      "Microsoft.DBforPostgreSQL/flexibleServers/stop/action",
    ]
  }
}

resource "azurerm_role_assignment" "stop_postgres" {
  scope              = data.azurerm_postgresql_flexible_server.this.id
  role_definition_id = azurerm_role_definition.stop_postgres.role_definition_resource_id
  principal_id       = azurerm_user_assigned_identity.stop_postgres.principal_id
}

resource "facets_actions" "stop_azure_postgres" {
  name                 = "Stop Azure Database"
  cloud_action         = true
  facets_resource_name = var.instance_name
  facets_environment   = local.environment
  facets_resource      = { kind = "postgres" }

  # Azure accepts only its own audience, so the step needs a second token.
  extra_audiences = [{
    audience   = local.azure_audience
    token_path = local.azure_token_path
  }]

  steps = [{
    name  = "stop"
    image = "mcr.microsoft.com/azure-cli:2.64.0"
    env = {
      AZURE_CLIENT_ID            = azurerm_user_assigned_identity.stop_postgres.client_id
      AZURE_TENANT_ID            = azurerm_user_assigned_identity.stop_postgres.tenant_id
      AZURE_FEDERATED_TOKEN_FILE = local.azure_token_path
      SERVER_ID                  = data.azurerm_postgresql_flexible_server.this.id
    }
    script = <<-EOT
      #!/bin/bash
      set -e
      az login --service-principal \
        --username "$AZURE_CLIENT_ID" \
        --tenant "$AZURE_TENANT_ID" \
        --federated-token "$(cat "$AZURE_FEDERATED_TOKEN_FILE")" \
        --output none
      az postgres flexible-server stop --ids "$SERVER_ID"
    EOT
  }]
}
