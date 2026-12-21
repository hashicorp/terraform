variable "additional_keys" {
  type    = set(string)
  default = []
}

stack "child" {
  source = "../deferred-component-for-each-from-component"

  inputs = {
    additional_keys = var.additional_keys
  }
}
