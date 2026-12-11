required_providers {
  terraform = {
    source = "terraform.io/builtin/terraform"
  }
}

provider "terraform" "default" {}

variable "name" {
  type = string
}

component "root" {
  source = "./"

  inputs = {
    name = var.name
  }

  providers = {
    terraform = provider.terraform.default
  }
}

output "id" {
  type  = string
  value = component.root.id
}
