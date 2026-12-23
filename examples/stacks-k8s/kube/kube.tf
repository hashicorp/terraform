terraform {
  required_providers {
    kubernetes = {
      source  = "hashicorp/kubernetes"
      version = "~> 2.32.0"
    }
  }
}

variable "widget_message" {
  type = string
}

resource "kubernetes_namespace_v1" "demo_ns" {
  metadata {
    name = "demo-ns"
  }
}

resource "kubernetes_manifest" "demo_widget" {
  manifest = {
    apiVersion = "example.com/v1"
    kind       = kubernetes_manifest.crd_widgets.object.spec.names.kind
    metadata = {
      name      = "deferred-demo"
      namespace = kubernetes_namespace_v1.demo_ns.id
    }
    spec = {
      message = var.widget_message
    }
  }
}
