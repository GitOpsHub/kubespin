---
title: kubespin logout
---

# kubespin logout

Clear cached sessions for one or more cloud providers

```text
kubespin logout [flags]
```

## Examples

```bash
  # Log out of every provider
  kubespin logout

  # Just GCP
  kubespin logout --only gcp
```

## Options

```text
  -h, --help[=true|false]   help for logout
      --only strings        comma-separated providers to log out of, e.g. aws,gcp (default: all)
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

