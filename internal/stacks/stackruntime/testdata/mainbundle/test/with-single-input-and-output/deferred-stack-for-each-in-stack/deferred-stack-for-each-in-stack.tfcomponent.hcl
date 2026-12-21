variable "additional_keys" {
  type    = set(string)
  default = []
}

stack "outer" {
  source = "../deferred-stack-for-each-from-component"

  inputs = {
    additional_keys = var.additional_keys
  }
}
