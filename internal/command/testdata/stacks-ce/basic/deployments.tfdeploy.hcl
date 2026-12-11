store "tfvars" "shared" {
  path = "vars/shared.tfvars"
}

deployment_auto_approve "no_destroy" {
  check {
    condition = context.plan.changes.remove == 0
    reason    = "Plan destroys ${context.plan.changes.remove} resources."
  }
}

deployment_group "dev" {
  auto_approve_checks = [deployment_auto_approve.no_destroy]
}

deployment "dev" {
  inputs = {
    name     = "dev"
    replicas = store.tfvars.shared.replicas
  }
  deployment_group = deployment_group.dev
}

deployment "prod" {
  inputs = {
    name = "prod"
  }
}
