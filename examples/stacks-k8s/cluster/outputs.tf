output "cluster_url" {
  value = kind_cluster.demo.endpoint
}

output "cluster_ca" {
  value = kind_cluster.demo.cluster_ca_certificate
}

output "client_certificate" {
  value = kind_cluster.demo.client_certificate
}

output "client_key" {
  sensitive = true
  value     = kind_cluster.demo.client_key
}
