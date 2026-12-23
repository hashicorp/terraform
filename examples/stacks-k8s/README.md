# stacks-k8s

This is the prototypical k8s example for Stacks, taken from the [official tutorial](https://developer.hashicorp.com/terraform/tutorials/cloud/stacks-eks-deferred), replacing EKS with `kind` (Kubernetes IN Docker). There are also some slight adjustments to show deployment group rules and removal of blocks that stacks-ce can't support. A new deployment takes 3 rounds of applies to converge:

1. Create the k8s cluster
2. Create the namespace and the widget CRD
3. Create an example widget based off that CRD

To run this example you'll need a docker engine running locally (like [`colima`](https://github.com/abiosoft/colima) or Docker Desktop), then run `terraform init` and `terraform apply`.

Each cluster's kubeconfig is written to `~/.kube/<cluster_name>-config`, which can be used to check what's created/modified:

```bash
export KUBECONFIG="$HOME/.kube/stacks-demo-dev-config" # or "stacks-demo-qa-config" for "qa"

kubectl cluster-info
kubectl get nodes
kubectl get crd widgets.example.com
kubectl get namespace demo-ns
kubectl get widgets.example.com -n demo-ns
kubectl get widgets.example.com deferred-demo -n demo-ns -o yaml
```
