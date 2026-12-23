required_providers {
  kind = {
    source  = "tehcyx/kind"
    version = "~> 0.13.0"
  }
  kubernetes = {
    source  = "hashicorp/kubernetes"
    version = "~> 2.32.0"
  }
}

variable "cluster_name" {
  type = string
}

provider "kind" "main" {}

component "cluster" {
  source = "./cluster"

  providers = {
    kind = provider.kind.main
  }

  inputs = {
    cluster_name = var.cluster_name
  }
}

# Configured from the cluster component's outputs, which are unknown until the
# cluster exists, so the first plan defers everything in the kube component.
provider "kubernetes" "main" {
  config {
    host                   = component.cluster.cluster_url
    cluster_ca_certificate = component.cluster.cluster_ca
    client_certificate     = component.cluster.client_certificate
    client_key             = component.cluster.client_key
  }
}

component "kube" {
  source = "./kube"

  providers = {
    kubernetes = provider.kubernetes.main
  }

  inputs = {
    widget_message = "Hello from ${var.cluster_name}!"
  }
}
