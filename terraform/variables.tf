variable "project_id" {
  description = "GCP project ID"
  type        = string
}

variable "zones" {
  description = "Zone pool, spread evenly, with fewer spot VMs in zones that reclaimed many lately; empty falls back to the zones of region"
  type        = list(string)
  default     = []
}

variable "runner_labels" {
  description = "Extra labels set on every runner VM and its boot disk, for example to attribute their cost in billing reports; gcrunner=true is always set"
  type        = map(string)
  default     = {}

  validation {
    condition = alltrue([
      for k, v in var.runner_labels :
      can(regex("^[a-z][a-z0-9_-]{0,62}$", k)) && can(regex("^[a-z0-9_-]{0,63}$", v)) && k != "gcrunner"
    ])
    error_message = "runner_labels keys must start with a lowercase letter, and keys and values may use only lowercase letters, digits, - and _ (at most 63 characters); gcrunner is reserved."
  }

  validation {
    condition     = length(var.runner_labels) <= 63
    error_message = "runner_labels allows at most 63 entries: Compute Engine allows 64 labels per resource, and gcrunner=true is always added."
  }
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
