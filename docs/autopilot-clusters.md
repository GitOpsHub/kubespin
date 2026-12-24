# Autopilot clusters

One flag, `--autopilot`, swaps standard node-pool provisioning for each
provider's fully-managed compute mode: **GKE Autopilot** on GCP and **EKS
Auto Mode** on AWS. It is opt-in — omitting it leaves `apply`'s default
behavior (manually-sized node pools, `cluster-autoscaler` as an
addon) unchanged. **kubespin does not support this on Azure yet**: AKS has an
equivalent (AKS Automatic, node autoprovisioning), but `--autopilot` is
rejected on `--provider azure`.

Argo CD is installed and the cluster is registered exactly the same way as
any other `apply` — Autopilot/Auto Mode only change how compute is
provisioned, not the rest of the `pending → ... → ready` flow.

## GCP: GKE Autopilot

```bash
kubespin apply \
  --provider gcp \
  --gcp-project kubernetes-dev-502710 \
  --region us-central1 \
  --cluster-id gke-autopilot-01 \
  --access private \
  --autopilot \
  --github-org "$GITHUB_ORG"
```

Public access, restricted to the caller's own IP (without
`--authorized-cidrs` it is open to the internet):

```bash
kubespin apply \
  --provider gcp \
  --gcp-project kubernetes-dev-502710 \
  --region us-central1 \
  --cluster-id gke-autopilot-01 \
  --access public \
  --authorized-cidrs "$(curl -s ifconfig.me)/32" \
  --autopilot \
  --github-org "$GITHUB_ORG"
```

GKE manages node pools, node autoscaling, and node OS/security patching
itself. An Autopilot cluster's resolved addon set carries **only Argo CD** —
`--size` has no effect on the addon set under `--autopilot` (it still exists
as a flag, since it is meaningless to reject outright, but nothing beyond
Argo CD is delivered).

`--access`/`--authorized-cidrs`/`--gcp-public-nodes`/`--subnets` all behave
the same as on a standard GKE cluster — Autopilot only changes compute
management, not the control plane's network exposure.

## AWS: EKS Auto Mode

```bash
kubespin apply \
  --provider aws \
  --region us-east-1 \
  --cluster-id eks-auto-01 \
  --access private \
  --autopilot \
  --github-org "$GITHUB_ORG"
```

Public access (restricts the otherwise-open `0.0.0.0/0` default to the
caller's own IP):

```bash
kubespin apply \
  --provider aws \
  --region us-east-1 \
  --cluster-id eks-auto-01 \
  --access public \
  --authorized-cidrs "$(curl -s ifconfig.me)/32" \
  --autopilot \
  --github-org "$GITHUB_ORG"
```

EKS Auto Mode provisions compute, block storage, and load balancing itself.
As with GKE Autopilot, kubespin's resolved Helm addon set carries only Argo
CD. Two EKS-managed addons remain outside that Helm-based addon set and are
still handled directly by the provisioner: `aws-ebs-csi-driver` is skipped
(Auto Mode's built-in block storage replaces it) and `aws-efs-csi-driver` is
still installed, since EFS has no Auto Mode equivalent.

If you pass your own `--subnets`, tag them so Auto Mode can place load
balancers: `kubernetes.io/role/elb=1` on public subnets and
`kubernetes.io/role/internal-elb=1` on private ones. Without them the Argo CD
install times out waiting for its load balancer. Subnets kubespin creates are
tagged already.

### Spot instances

Add `--spot` to run an Auto Mode cluster on spot capacity:

```bash
kubespin apply \
  --provider aws \
  --region us-east-1 \
  --cluster-id eks-auto-spot-01 \
  --access public \
  --authorized-cidrs "$(curl -s https://checkip.amazonaws.com)/32" \
  --autopilot --spot \
  --github-org "$GITHUB_ORG"
```

kubespin applies one extra Karpenter `NodePool`, `kubespin-spot`, before
anything is scheduled. It outranks Auto Mode's built-in pools, so new nodes
prefer spot. The built-in on-demand pools stay enabled as the fallback, so
**on-demand nodes can still appear**, mostly when spot is short. Adding
`--spot` to a running cluster affects new nodes; it does not itself replace
the on-demand ones already there.

`autopilotSpot: true` is the `cluster.yaml` equivalent. An `apply` of the same
cluster with `--autopilot` but without `--spot` removes the pool, and its
nodes drain onto on-demand ones.

GKE Autopilot has no cluster-wide switch: request spot per pod with the
`cloud.google.com/gke-spot: "true"` node selector.

## What `--autopilot` changes under the hood

- **No node-pool flags.** `--instance-type`, `--min-size`, `--max-size`,
  `--desired-size`, and `--disk-size` are all rejected if passed explicitly
  alongside `--autopilot` (and so is `--spot` on GCP) — the provider manages compute itself,
  so kubespin treats silently discarding one of these as more likely to
  surprise an operator than erroring outright.
- **Only Argo CD in `addons.yaml`.** Every catalog Helm addon (cert-manager,
  monitoring, ingress, Kyverno, `cluster-autoscaler`, and so on)
  is dropped for an Autopilot/Auto Mode cluster — Argo CD is installed and
  the cluster registers, but nothing else syncs from the cluster repo unless
  a per-cluster override patch adds it back.
- **IAM (AWS only).** EKS Auto Mode needs a dedicated node role, distinct
  from the role manually-managed node groups use, with
  `AmazonEKSWorkerNodeMinimalPolicy` + `AmazonEC2ContainerRegistryPullOnly`
  attached (there is no single "Auto Mode node policy" — AWS documents this
  exact pair). The cluster role gets four extra managed policies beyond the
  standard `AmazonEKSClusterPolicy`: `AmazonEKSComputePolicy`,
  `AmazonEKSBlockStoragePolicyV2` (note the `V2` suffix —
  `AmazonEKSBlockStoragePolicy` without it does not exist),
  `AmazonEKSLoadBalancingPolicy`, and `AmazonEKSNetworkingPolicy`; its trust
  policy also grants `sts:TagSession` (not just `sts:AssumeRole`), which Auto
  Mode's tag-based resource scoping requires. Kubespin provisions and tears
  all of this down automatically; there is nothing extra to configure.

## Teardown

Delete works identically to any other cluster — **`--autopilot` is not
needed on delete.** Kubespin detects Autopilot/Auto Mode from the live
cluster itself (GKE's `Autopilot.Enabled`, EKS's `ComputeConfig.Enabled`)
rather than trusting the flags a `delete` invocation happens to pass, since
`delete` reconstructs its spec from flags with no `cluster.yaml` to read
`autopilot: true` back from:

```bash
kubespin delete --provider gcp --gcp-project kubernetes-dev-502710 \
  --region us-central1 --cluster-id gke-autopilot-01

kubespin delete --provider aws --region us-east-1 --cluster-id eks-auto-01
```

## Reusing a `--cluster-id` after delete

`kubespin delete` removes the cluster's registry record once teardown
finishes, so the same `--cluster-id` can be applied again straight away. A
record an older kubespin binary left at `decommissioned` is also reusable:
`apply` replaces it with a fresh `pending` record.

A cluster left at `decommissioning` is different. Its teardown failed part-way,
so `apply` refuses it until you run `kubespin delete` again to finish the
teardown.

## Azure

`--autopilot` is not available for `--provider azure`. AKS's equivalents, node
autoprovisioning and the Automatic SKU, are in the stable Azure SDK from v7.2.0
and v7.3.0, but kubespin is still on v6 and does not implement them; standard AKS node pools with
the `cluster-autoscaler` addon remain the only supported path on Azure for
now.
