required_providers {
  testing = {
    source  = "hashicorp/testing"
    version = "0.1.0"
  }
}

provider "testing" "default" {}

provider "testing" "child" {
  for_each = toset(split(",", component.parent.id))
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
  for_each = toset(split(",", component.parent.id))
  source   = "../"

  providers = {
    testing = provider.testing.child[each.key]
  }

  inputs = {
    id    = "child:${each.key}"
    input = "child:${each.key}"
  }
}
