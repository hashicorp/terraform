required_providers {
  testing = {
    source  = "hashicorp/testing"
    version = "0.1.0"
  }
}

provider "testing" "default" {}

variable "additional_keys" {
  type    = set(string)
  default = []
}

component "parent" {
  source = "../"

  providers = {
    testing = provider.testing.default
  }

  inputs = {
    input = "parent"
  }
}

component "child" {
  // component.parent.id will be unknown during the first plan of this stack, forcing
  // this expansion to be deferred. The follow-up plan will allow the child component to be
  // expanded.
  for_each = setunion(toset(split(",", component.parent.id)), var.additional_keys)

  source = "../"

  providers = {
    testing = provider.testing.default
  }

  inputs = {
    id    = "child:${each.key}"
    input = "child:${each.value}"
  }
}
