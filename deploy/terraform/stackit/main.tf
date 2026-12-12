# Everything sovgate needs on STACKIT:
#
#   SKE cluster          runs the gateway pods
#   PostgreSQL Flex      teams, keys, budgets and the usage ledger
#   Redis                shared rate limit buckets across replicas
#   Model Serving token  credentials for STACKIT AI Model Serving
#
# Secrets never leave this module as plain outputs. They are written into a
# Kubernetes Secret that the Helm chart mounts, and every credential rotates
# on a schedule.

locals {
  cluster_name = var.name
}

# Rotate credentials every 80 days, before the usual 90 day policy limit.
resource "time_rotating" "credentials" {
  rotation_days = 80
}

resource "stackit_ske_cluster" "this" {
  project_id = var.project_id
  name       = local.cluster_name

  node_pools = [
    {
      name               = "default"
      machine_type       = var.node_machine_type
      os_name            = "flatcar"
      minimum            = var.node_count.min
      maximum            = var.node_count.max
      availability_zones = var.availability_zones
      volume_type        = "storage_premium_perf1"
      volume_size        = 40
    }
  ]

  maintenance = {
    enable_kubernetes_version_updates    = true
    enable_machine_image_version_updates = true
    start                                = var.maintenance_window.start
    end                                  = var.maintenance_window.end
  }
}

resource "stackit_ske_kubeconfig" "this" {
  project_id   = var.project_id
  cluster_name = stackit_ske_cluster.this.name

  refresh        = true
  expiration     = 7200
  refresh_before = 3600
}

locals {
  kubeconfig = yamldecode(stackit_ske_kubeconfig.this.kube_config)
  kube = {
    host = local.kubeconfig.clusters[0].cluster.server
    ca   = base64decode(local.kubeconfig.clusters[0].cluster["certificate-authority-data"])
    cert = base64decode(local.kubeconfig.users[0].user["client-certificate-data"])
    key  = base64decode(local.kubeconfig.users[0].user["client-key-data"])
  }

  # Only the cluster's own egress addresses (plus optional admin networks) may
  # reach the databases.
  data_acl = concat(stackit_ske_cluster.this.egress_address_ranges, var.allowed_cidrs)
}

resource "stackit_postgresflex_instance" "this" {
  project_id      = var.project_id
  name            = "${var.name}-pg"
  version         = var.postgres_version
  flavor_id       = var.postgres_flavor_id
  backup_schedule = "30 1 * * *"
  retention_days  = 32

  storage = {
    class = "premium-perf2-stackit"
    size  = 10
  }

  network = {
    acl = local.data_acl
  }
}

resource "stackit_postgresflex_user" "sovgate" {
  project_id  = var.project_id
  instance_id = stackit_postgresflex_instance.this.instance_id
  username    = "sovgate"
  roles       = ["login"]

  rotate_when_changed = {
    rotation = time_rotating.credentials.id
  }
}

resource "stackit_postgresflex_database" "sovgate" {
  project_id  = var.project_id
  instance_id = stackit_postgresflex_instance.this.instance_id
  name        = "sovgate"
  owner       = stackit_postgresflex_user.sovgate.username
}

resource "stackit_redis_instance" "this" {
  project_id = var.project_id
  name       = "${var.name}-redis"
  version    = "7"
  plan_name  = var.redis_plan

  parameters = {
    sgw_acl           = join(",", local.data_acl)
    enable_monitoring = false
  }
}

resource "stackit_redis_credential" "sovgate" {
  project_id  = var.project_id
  instance_id = stackit_redis_instance.this.instance_id

  rotate_when_changed = {
    rotation = time_rotating.credentials.id
  }
}

resource "stackit_modelserving_token" "sovgate" {
  project_id  = var.project_id
  name        = "${var.name}-gateway"
  description = "Used by sovgate to call STACKIT AI Model Serving."

  rotate_when_changed = {
    rotation = time_rotating.credentials.id
  }
}

resource "random_password" "admin_token" {
  length  = 40
  special = false
}

resource "kubernetes_namespace_v1" "sovgate" {
  metadata {
    name = "sovgate"
    labels = {
      "app.kubernetes.io/part-of"          = "sovgate"
      "pod-security.kubernetes.io/enforce" = "restricted"
    }
  }
}

locals {
  pg_host = stackit_postgresflex_instance.this.connection_info.write.host
  pg_port = stackit_postgresflex_instance.this.connection_info.write.port
}

# The Helm chart expects exactly these keys (see existingSecret in values.yaml).
resource "kubernetes_secret_v1" "sovgate" {
  metadata {
    name      = "sovgate"
    namespace = kubernetes_namespace_v1.sovgate.metadata[0].name
  }

  data = {
    DATABASE_URL        = "postgres://${stackit_postgresflex_user.sovgate.username}:${urlencode(stackit_postgresflex_user.sovgate.password)}@${local.pg_host}:${local.pg_port}/${stackit_postgresflex_database.sovgate.name}?sslmode=require"
    REDIS_URL           = stackit_redis_credential.sovgate.uri
    STACKIT_AI_TOKEN    = stackit_modelserving_token.sovgate.token
    SOVGATE_ADMIN_TOKEN = random_password.admin_token.result
  }
}
