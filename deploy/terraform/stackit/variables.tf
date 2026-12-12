variable "project_id" {
  description = "STACKIT project ID."
  type        = string
}

variable "region" {
  description = "STACKIT region."
  type        = string
  default     = "eu01"
}

variable "service_account_key_path" {
  description = "Path to the service account key JSON used by the provider."
  type        = string
  default     = null
}

variable "name" {
  description = "Prefix for every resource name."
  type        = string
  default     = "sovgate"

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{1,10}$", var.name))
    error_message = "name must be 2 to 11 lowercase letters, digits or dashes (SKE cluster names are short)."
  }
}

variable "node_machine_type" {
  description = "Machine type of the SKE node pool."
  type        = string
  default     = "c1.2"
}

variable "node_count" {
  description = "Minimum and maximum nodes in the pool."
  type = object({
    min = number
    max = number
  })
  default = { min = 2, max = 4 }

  validation {
    condition     = var.node_count.min >= 1 && var.node_count.max >= var.node_count.min
    error_message = "node_count.min must be at least 1 and not larger than node_count.max."
  }
}

variable "availability_zones" {
  description = "Zones for the node pool. Spread across zones so one zone outage keeps the gateway up."
  type        = list(string)
  default     = ["eu01-1", "eu01-2"]
}

variable "postgres_flavor_id" {
  description = "PostgreSQL Flex flavor. A -replica flavor runs three nodes with automatic failover."
  type        = string
  default     = "2.4-replica"
}

variable "postgres_version" {
  description = "PostgreSQL major version."
  type        = string
  default     = "17"
}

variable "redis_plan" {
  description = "Redis plan. Rate limit counters are small, the smallest replicated plan is enough."
  type        = string
  default     = "stackit-redis-1.2.10-replica"
}

variable "allowed_cidrs" {
  description = "Networks allowed to reach PostgreSQL and Redis besides the cluster egress ranges, for example an admin VPN."
  type        = list(string)
  default     = []
}

variable "maintenance_window" {
  description = "Weekly window in which SKE may update Kubernetes and node images."
  type = object({
    start = string
    end   = string
  })
  default = { start = "02:00:00+01:00", end = "04:00:00+01:00" }
}
