variable "project_id" {
  description = "GCP project ID"
  type        = string
}

variable "zones" {
  description = "Zone pool, spread evenly, with fewer spot VMs in zones that reclaimed many lately; empty falls back to the zones of region"
  type        = list(string)
  default     = []
}

variable "network" {
  description = "VPC network runner VMs join, as a URL such as projects/PROJECT/global/networks/NAME; empty uses the project's default network"
  type        = string
  default     = ""
}

variable "subnetwork" {
  description = "Subnetwork runner VMs join, as a URL such as projects/PROJECT/regions/REGION/subnetworks/NAME; required when the network is custom-mode, empty lets Compute Engine pick one in auto-mode networks"
  type        = string
  default     = ""
}

variable "region" {
  description = "GCP region"
  type        = string
  default     = "us-central1"
}

variable "enable_cache" {
  description = "Create GCS cache bucket"
  type        = bool
  default     = true
}

variable "cache_bucket_name" {
  description = "Custom cache bucket name (auto-generated if empty)"
  type        = string
  default     = ""
}

variable "image_project" {
  description = "Project with runner VM images"
  type        = string
  default     = "gcrunner-images"
}

variable "function_name" {
  description = "Cloud Run service name"
  type        = string
  default     = "gcrunner-webhook"
}

variable "gcrunner_version" {
  description = "gcrunner orchestrator image tag to deploy"
  type        = string
  default     = "v0.2.0"
}

variable "enable_registry" {
  description = "Create the Artifact Registry repository jobs push to and a read-through cache in every pool region"
  type        = bool
  default     = true
}

variable "registry_retention_days" {
  description = "Days an image stays in the registry and its regional caches"
  type        = number
  default     = 10

  validation {
    condition     = var.registry_retention_days > 0
    error_message = "registry_retention_days must be greater than zero."
  }
}

variable "task_dispatch_rate" {
  description = "Most tasks per second the queue hands to the orchestrator; Cloud Tasks ramps up to it from a few per second, and GitHub refuses runner registrations sustained above about 3 per second"
  type        = number
  default     = 10

  validation {
    condition     = var.task_dispatch_rate > 0 && var.task_dispatch_rate <= 500
    error_message = "task_dispatch_rate must be between 1 and 500, the Cloud Tasks ceiling."
  }
}

variable "telemetry_endpoint" {
  description = "OTLP/HTTP base URL to push the orchestrator's metrics to (for Prometheus, its /api/v1/otlp path); empty disables metrics"
  type        = string
  default     = ""
}

variable "telemetry_headers" {
  description = "Headers sent with every metrics push, as Name=value pairs separated by commas; for monitoring.appwrite.systems the Cloudflare Access service token pair"
  type        = string
  default     = ""
  sensitive   = true
}

variable "telemetry_environment" {
  description = "deployment.environment.name every metric carries"
  type        = string
  default     = "production"
}

variable "viewers" {
  description = "IAM members granted roles/viewer on the project, such as a monitoring tool's principal; Viewer reads configuration, metrics and logs but no secret values"
  type        = list(string)
  default     = []
}
