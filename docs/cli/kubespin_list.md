---
title: kubespin list
---

# kubespin list

List clusters recorded in the cluster registry

## Synopsis

list queries the Postgres cluster registry (KUBESPIN_REGISTRY_DSN) and prints
every registered cluster along with its provider, region, access mode, size,
current phase, and active lease (if any).

list is strictly read-only: it never runs schema migrations or calls any cloud
API. The registry is a resume log for apply and delete rather than a live
cloud inventory.

```text
kubespin list [flags]
```

## Examples

```bash
  # List every registered cluster
  kubespin list

  # Filter by provider and phase
  kubespin list --provider aws --phase ready

  # Output as JSON
  kubespin list --output json
```

## Options

```text
  -h, --help[=true|false]   help for list
  -o, --output string       output format: table, json, or yaml (default "table")
      --phase string        filter by phase: pending, cluster-created, repo-pushed, argocd-installed, ready, decommissioning, decommissioned
      --provider string     filter by cloud provider: aws, gcp, or azure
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

