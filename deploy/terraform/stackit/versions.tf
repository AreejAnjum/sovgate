terraform {
  required_version = ">= 1.8"

  required_providers {
    stackit = {
      source  = "stackitcloud/stackit"
      version = "~> 0.94"
    }
    kubernetes = {
      source  = "hashicorp/kubernetes"
      version = "~> 2.35"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.6"
    }
    time = {
      source  = "hashicorp/time"
      version = "~> 0.12"
    }
  }
}

provider "stackit" {
  default_region           = var.region
  service_account_key_path = var.service_account_key_path
}

# The cluster does not exist before the first apply, so the Kubernetes
# provider reads its credentials from the kubeconfig this module creates.
provider "kubernetes" {
  host                   = local.kube.host
  cluster_ca_certificate = local.kube.ca
  client_certificate     = local.kube.cert
  client_key             = local.kube.key
}
