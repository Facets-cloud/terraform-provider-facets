variable "environment_unique_name" {
  type        = string
  description = "Unique name of the Facets environment"
}

variable "instance_name" {
  type        = string
  description = "Blueprint resource name the scale actions attach to"
}

variable "namespace" {
  type        = string
  description = "Namespace of the deployment to scale"
}

variable "deployment_name" {
  type        = string
  description = "Deployment to scale"
}
