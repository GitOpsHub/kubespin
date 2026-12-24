---
title: kubespin info
---

# kubespin info

Show registry state and Argo CD access details for a cluster

## Synopsis

info queries the Postgres cluster registry (KUBESPIN_REGISTRY_DSN) for a
single cluster's recorded phase, lease status, and captured Argo CD connection
details (endpoint, username, kubeconfig context).

By default, the Argo CD admin password is masked; pass --show-password to print
it in plain text. info is strictly read-only and never runs schema migrations
or calls any cloud API.

```text
kubespin info [flags]
```

## Examples

```bash
  # Show cluster status and masked Argo CD details
  kubespin info --cluster-id demo-aws

  # Include the Argo CD admin password
  kubespin info --cluster-id demo-aws --show-password

  # Output as JSON
  kubespin info --cluster-id demo-aws --output json
```

## Options

```text
      --cluster-id string            cluster identifier to inspect
  -h, --help[=true|false]            help for info
  -o, --output string                output format: text, json, or yaml (default "text")
      --show-password[=true|false]   print the captured Argo CD admin password in plain text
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

