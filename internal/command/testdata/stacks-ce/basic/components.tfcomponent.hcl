required_providers {
  terraform = {
    source = "terraform.io/builtin/terraform"
  }
}

provider "terraform" "default" {}

variable "name" {
  type = string
}

variable "replicas" {
  type    = number
  default = 1
}

component "app" {
  source = "./modules/app"

  inputs = {
    name     = var.name
    replicas = var.replicas
  }

  providers = {
    terraform = provider.terraform.default
  }
}

component "worker" {
  source = "./modules/worker"

  inputs = {
    app_id = component.app.id
  }

  providers = {
    terraform = provider.terraform.default
  }
}

output "app_id" {
  type  = string
  value = component.app.id
}
