terraform {
  required_providers {
    facets = {
      source = "facets-cloud/facets"
    }
  }
}

variable "control_plane_url" {
  type = string
}

variable "control_plane_username" {
  type = string
}

variable "control_plane_token" {
  type      = string
  sensitive = true
  ephemeral = true
}

variable "permission_keys" {
  type = set(string)
}

variable "project" {
  type = string
}

variable "environment_id" {
  type = string
}

variable "account_id" {
  type = string
}

variable "resource_group_id" {
  type = string
}

variable "person_email" {
  type = string
}

provider "facets" {
  control_plane_url      = var.control_plane_url
  control_plane_username = var.control_plane_username
  control_plane_token    = var.control_plane_token
}

resource "facets_access_role" "reader" {
  name        = "project-reader"
  description = "Project read access"
  permissions = var.permission_keys
}

resource "facets_access_group" "readers" {
  name               = "project-readers"
  base_role          = "CC-GUEST"
  additional_roles   = [facets_access_role.reader.name]
  environment_roles  = { (var.environment_id) = facets_access_role.reader.name }
  projects           = [var.project]
  environment_ids    = [var.environment_id]
  accounts           = [var.account_id]
  resource_group_ids = [var.resource_group_id]
}

resource "facets_access_person" "reader" {
  email  = var.person_email
  groups = [facets_access_group.readers.name]
}
