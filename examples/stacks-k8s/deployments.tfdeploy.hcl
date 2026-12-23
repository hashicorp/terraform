deployment "dev" {
  deployment_group = deployment_group.non_prod
  inputs = {
    cluster_name = "stacks-demo-dev"
  }
}

deployment "qa" {
  deployment_group = deployment_group.non_prod
  inputs = {
    cluster_name = "stacks-demo-qa"
  }
}

# Non-prod deployments will auto-approve any plan that only contains updates
deployment_group "non_prod" {
  auto_approve_checks = [deployment_auto_approve.updates_only]
}

deployment_auto_approve "updates_only" {
  check {
    condition = context.plan.changes.add == 0
    reason    = "Plan creates ${context.plan.changes.add} resources."
  }

  check {
    condition = context.plan.changes.remove == 0
    reason    = "Plan destroys ${context.plan.changes.remove} resources."
  }

  check {
    condition = context.plan.changes.defer == 0
    reason    = "Plan has ${context.plan.changes.defer} deferred resources."
  }
}
