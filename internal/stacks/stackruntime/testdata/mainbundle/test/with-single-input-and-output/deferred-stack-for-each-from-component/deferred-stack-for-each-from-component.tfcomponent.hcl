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

stack "child" {
  source   = "../../with-single-input/valid"
  for_each = setunion(toset(split(",", component.parent.id)), var.additional_keys)

  inputs = {
    id    = "child:${each.key}"
    input = "child:${each.value}"
  }
}
