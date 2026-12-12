output "cluster_name" {
  description = "SKE cluster name."
  value       = stackit_ske_cluster.this.name
}

output "kubernetes_version" {
  description = "Kubernetes version the cluster runs."
  value       = stackit_ske_cluster.this.kubernetes_version_used
}

output "kubeconfig" {
  description = "Short lived admin kubeconfig. Write it to a file with: tofu output -raw kubeconfig > kubeconfig"
  value       = stackit_ske_kubeconfig.this.kube_config
  sensitive   = true
}

output "postgres_host" {
  description = "PostgreSQL Flex write endpoint."
  value       = local.pg_host
}

output "secret_name" {
  description = "Kubernetes Secret with DATABASE_URL, REDIS_URL, STACKIT_AI_TOKEN and SOVGATE_ADMIN_TOKEN."
  value       = "${kubernetes_secret_v1.sovgate.metadata[0].namespace}/${kubernetes_secret_v1.sovgate.metadata[0].name}"
}
