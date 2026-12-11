terraform {
  required_providers {
    terraform = {
      source = "terraform.io/builtin/terraform"
    }
  }
}

variable "app_id" {
  type = string
}

resource "terraform_data" "worker" {
  input = "worker for ${var.app_id}"
}
