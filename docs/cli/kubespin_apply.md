---
title: kubespin apply
---

# kubespin apply

Create or reconcile a cluster to match its desired state

## Synopsis

apply drives the full provisioning state machine: acquire the cluster lease,
create the cluster, create and seed its repository, install Argo CD, and
mark the cluster ready.

apply is idempotent and resumable. A repeat run with no changes performs no
cloud calls and produces no commits; a failed run resumes from the phase
recorded in the cluster registry.

The spec may come from a cluster.yaml — the same file the cluster's repository
holds — or from the flags below, which override the file when given.

Installing Argo CD is not a push from inside the cluster: apply connects
directly to the API server (via the Helm SDK) from whatever machine runs this
command. For --access private, that means the operator's machine needs
network reachability into the cluster's VPC/VNet (VPN, peering, or a bastion)
— without it, apply will get stuck at the "install argocd" step with a DNS or
connection-timeout error. --access public avoids that, but on GCP it is not
enough by itself: GKE enables master-authorized-networks with an empty
allowlist by default, so nothing (not even the operator) can reach the public
endpoint until --authorized-cidrs includes the caller's IP. AWS and Azure
public endpoints are open to 0.0.0.0/0 unless --authorized-cidrs is set.

That step waits for Argo CD to actually be running, not just for its
manifests to be accepted, so it takes a few minutes on a fresh cluster while
images are pulled. An Argo CD that never becomes ready — pods that cannot be
scheduled or cannot pull — fails the step there rather than looking like
addons that silently never sync.

```text
kubespin apply [flags]
```

## Examples

```bash
  # AWS, private API server, default node pool, default size (small)
  kubespin apply --provider aws --region us-east-1 --cluster-id demo-aws \
    --access private \
    --github-org GitOpsHub

  # GCP, public API server, larger node pool — authorized-cidrs is required on GCP
  # for the operator's own machine to reach the endpoint and install Argo CD
  kubespin apply --provider gcp --gcp-project kubernetes-dev-502710 --region us-central1 \
    --cluster-id demo-gcp --access public --authorized-cidrs 203.0.113.4/32 \
    --size small \
    --instance-type e2-standard-4 --desired-size 3 \
    --github-org GitOpsHub

  # Azure, medium size (adds Velero + Falco onto the default addon set)
  kubespin apply --provider azure --azure-subscription 3df9adbd-ea55-4c92-964c-0252031979de --region eastus \
    --cluster-id demo-azure --access private --size medium \
    --instance-type Standard_D4s_v7 \
    --github-org GitOpsHub

  # Preview what apply would do without touching any cloud
  kubespin apply --spec ./cluster.yaml --dry-run
```

## Options

```text
      --access string                    API server exposure: private or public (default "private")
      --authorized-cidrs strings         CIDR blocks allowed to reach the API server when --access public (GCP: required to reach the endpoint at all, since GKE enables master-authorized-networks with an empty allowlist by default; AWS/Azure: public endpoints are open to 0.0.0.0/0 unless this is set)
      --autopilot[=true|false]           use each provider's fully-managed node mode instead of standard node pools: GKE Autopilot (GCP) or EKS Auto Mode (AWS). No Azure equivalent. --instance-type/--min-size/--max-size/--desired-size/--disk-size are rejected when set explicitly alongside this, since the provider manages compute itself. On AWS, add --spot to prefer spot instances, falling back to on-demand; on GCP --spot is rejected too, since GKE Autopilot picks spot per pod.
      --azure-subscription string        Azure subscription hosting the cluster (required for --provider azure)
      --cluster-id string                cluster identifier (also the repository suffix)
      --desired-size int32               desired size of the default node pool (--spot defaults this lower, see --spot) (default 2)
      --disk-size int32                  boot disk size in GB for the default node pool's nodes (0 = cloud default; GKE regional clusters multiply this by the number of zones, so it is worth setting explicitly on quota-constrained projects; --spot picks a smaller default, see --spot)
      --gcp-project string               GCP project hosting the cluster (required for --provider gcp)
      --gcp-public-nodes[=true|false]    give GKE nodes public IPs instead of provisioning a Cloud Router + Cloud NAT for them (GCP only). --spot already enables this; only needed to use it without spot.
      --github-base-url string           GitHub Enterprise API base URL (leave empty for github.com)
      --github-org string                GitHub organization cluster repositories are created in
      --github-upload-url string         GitHub Enterprise upload URL (leave empty for github.com)
  -h, --help[=true|false]                help for apply
      --instance-type string             instance type for the default node pool (defaults to a cloud-appropriate value per --provider when unset: m6i.large on aws, e2-standard-4 on gcp, Standard_D4s_v7 on azure; --spot picks a smaller cloud-appropriate default instead, see --spot; auto on aws with --spot picks the cheapest spot types by live price) (default "m6i.large")
      --kubeconfig string                path to the kubeconfig file to update when --update-kubeconfig is set (defaults to the cloud CLI's own default, typically ~/.kube/config or $KUBECONFIG)
      --kubernetes-version string        Kubernetes minor version, e.g. 1.34
      --max-size int32                   maximum size of the default node pool (--spot defaults this lower, see --spot) (default 5)
      --min-size int32                   minimum size of the default node pool (--spot defaults this lower, see --spot) (default 1)
      --provider string                  cloud provider: aws, gcp, or azure
      --region string                    cloud region
      --size string                      cluster size: small, medium, or large — determines the default addon set. Argo CD ships at every size, plus cluster-autoscaler on aws (GKE and AKS autoscale their node pools natively); medium adds Velero+Falco, large raises Pod Security policies to restricted (audit mode) and adds an OTel collector (default "small")
      --spec string                      path to a cluster.yaml describing the cluster
      --spot[=true|false]                one flag for the cheapest dev/learning cluster on any cloud: spot/preemptible instances (AWS/GCP; AKS's default pool must stay on-demand, so this part is a no-op on --provider azure), plus a smaller default --instance-type/--min-size/--max-size/--desired-size/--disk-size sized to still run the default (--size small) addon set (1/2/1 nodes; on AWS --instance-type becomes "auto": the cheapest 2 vCPU/4 GiB+ spot types by live spot price, e.g. t3.medium/t3a.medium/c6i.large, so EKS always launches the lowest-cost pool with capacity; e2-medium on GCP, Standard_B2s on Azure) — pass any of those flags explicitly to override just that piece. On GCP this also switches to a zonal cluster (eligible for GCP's free zonal-cluster tier) and gives nodes public IPs instead of provisioning Cloud NAT, unless --zone/--gcp-public-nodes override it.
      --subnet-cidr string               address prefix for the subnet kubespin creates when --subnets is omitted (Azure default 10.0.1.0/24, GCP default 10.0.0.0/20)
      --subnets strings                  existing subnets to place the cluster in
      --update-kubeconfig[=true|false]   update the local kubeconfig with a context for this cluster once apply succeeds, by shelling out to aws/gcloud/az (disable with --update-kubeconfig=false) (default true)
      --vnet-cidr string                 address space for the VNet kubespin creates when --subnets is omitted (Azure only, default 10.0.0.0/16)
      --vpc-cidr string                  address space for the VPC kubespin creates when --subnets is omitted (AWS only, default 10.0.0.0/16)
      --zone string                      GCP zone (e.g. us-central1-a) requesting a zonal GKE cluster instead of the default regional one (GCP only). --spot already sets this; only needed to pick a specific zone, or to go zonal without spot.
```

## Options inherited from parent commands

```text
      --config string          path to config file (default: $XDG_CONFIG_HOME/kubespin/config.yaml)
      --dry-run[=true|false]   resolve and report intended changes without performing them
      --log-format string      log output format: console (aligned columns for a human watching a run, colourised on a terminal), text (slog key=value), or json (default "console")
      --log-level string       log verbosity: debug, info, warn, error (default "info")
```

## See also

* [kubespin](kubespin.md) - Provision and manage Kubernetes clusters across EKS, GKE, and AKS

