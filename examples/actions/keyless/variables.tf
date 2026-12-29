variable "instance_name" {
  type = string
}

variable "environment_unique_name" {
  type = string
}

variable "aws_account_id" {
  type = string
}

variable "aws_region" {
  type = string
}

variable "db_instance_id" {
  type = string
}

variable "bucket" {
  type = string
}

variable "gcp_credential_config" {
  description = "The GCP account's external_account JSON, created when the account was linked"
  type        = string
}

variable "azure_resource_group" {
  type = string
}

variable "azure_location" {
  type = string
}

variable "azure_postgres_name" {
  type = string
}
