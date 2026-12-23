terraform {
  required_providers {
    kind = {
      source  = "tehcyx/kind"
      version = "~> 0.13.0"
    }
  }
}

# A local Kubernetes cluster running in Docker, standing in for the
# tutorial's EKS cluster. Its connection details are only known after it's
# created, so the kubernetes provider for the "kube" component is configured
# with unknown values on the first plan and defers its resources, exactly as
# with EKS.
resource "kind_cluster" "demo" {
  name            = var.cluster_name
  wait_for_ready  = true
  kubeconfig_path = pathexpand("~/.kube/${var.cluster_name}-config")
}
