required_providers {
  testing = {
    source  = "hashicorp/testing"
    version = "0.1.0"
  }
}

provider "testing" "default" {}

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
  source   = "../deferred-component-for-each-from-component"
  for_each = toset(split(",", component.parent.id))
}
