required_providers {
  testing = {
    source  = "hashicorp/testing"
    version = "0.1.0"
  }
}

provider "testing" "default" {}

provider "testing" "child" {
  for_each = toset(["fixed", component.parent.id])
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

component "direct_child" {
  for_each = toset(["fixed", component.parent.id])
  source   = "../"

  providers = {
    testing = provider.testing.default
  }

  inputs = {
    id    = "direct:${each.key}"
    input = each.value
  }
}

component "by_provider" {
  for_each = toset(["fixed", component.parent.id])
  source   = "../"

  providers = {
    testing = provider.testing.child[each.key]
  }

  inputs = {
    id    = "provider:${each.key}"
    input = each.key
  }
}

stack "child" {
  for_each = toset(["fixed", component.parent.id])
  source   = "../../with-single-input/valid"

  inputs = {
    id    = "stack:${each.key}"
    input = each.value
  }
}
