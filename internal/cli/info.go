package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/GitOpsHub/kubespin/internal/core"
	"github.com/GitOpsHub/kubespin/internal/registry"
)

type clusterInfo struct {
	Record registry.Record        `json:"record" yaml:"record"`
	ArgoCD *registry.ArgoCDAccess `json:"argocd,omitempty" yaml:"argocd,omitempty"`
}

func newInfoCommand() *cobra.Command {
	var (
		clusterID    string
		showPassword bool
		output       string
	)

	cmd := &cobra.Command{
		Use:   "info",
		Short: "Show registry state and Argo CD access details for a cluster",
		Long: `info queries the Postgres cluster registry (KUBESPIN_REGISTRY_DSN) for a
single cluster's recorded phase, lease status, and captured Argo CD connection
details (endpoint, username, kubeconfig context).

By default, the Argo CD admin password is masked; pass --show-password to print
it in plain text. info is strictly read-only and never runs schema migrations
or calls any cloud API.`,
		Example: `  # Show cluster status and masked Argo CD details
  kubespin info --cluster-id demo-aws

  # Include the Argo CD admin password
  kubespin info --cluster-id demo-aws --show-password

  # Output as JSON
  kubespin info --cluster-id demo-aws --output json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			id := core.ClusterID(clusterID)
			if err := id.Validate(); err != nil {
				return fmt.Errorf("invalid --cluster-id: %w", err)
			}
			if err := validateInfoOutput(output); err != nil {
				return err
			}

			_, reg, err := registryReadOnlyPrereqs(cmd)
			if err != nil {
				return err
			}
			defer closeRegistry(reg)

			ctx := cmd.Context()
			rec, err := reg.Get(ctx, id)
			if err != nil {
				return fmt.Errorf("reading cluster %s: %w", id, err)
			}

			info := clusterInfo{Record: rec}
			access, err := reg.GetArgoCDAccess(ctx, id)
			switch {
			case err == nil:
				if !showPassword && access.Password != "" {
					access.Password = "********"
				}
				info.ArgoCD = &access
			case errors.Is(err, registry.ErrNotFound):
			default:
				return fmt.Errorf("reading argocd access for %s: %w", id, err)
			}

			return writeInfoOutput(cmd.OutOrStdout(), info, output)
		},
	}

	fs := cmd.Flags()
	fs.StringVar(&clusterID, "cluster-id", "", "cluster identifier to inspect")
	fs.BoolVar(&showPassword, "show-password", false, "print the captured Argo CD admin password in plain text")
	fs.StringVarP(&output, "output", "o", "text", "output format: text, json, or yaml")
	return cmd
}

func validateInfoOutput(output string) error {
	switch output {
	case "text", "json", "yaml":
		return nil
	default:
		return fmt.Errorf("%w: output %q must be text, json, or yaml", ErrConfig, output)
	}
}

func writeInfoOutput(w io.Writer, info clusterInfo, format string) error {
	switch format {
	case "json":
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(info); err != nil {
			return fmt.Errorf("encoding cluster info as json: %w", err)
		}
		return nil
	case "yaml":
		raw, err := yaml.Marshal(info)
		if err != nil {
			return fmt.Errorf("encoding cluster info as yaml: %w", err)
		}
		if _, err := w.Write(raw); err != nil {
			return fmt.Errorf("writing cluster info: %w", err)
		}
		return nil
	default:
		return writeInfoText(w, info)
	}
}

func writeInfoText(w io.Writer, info clusterInfo) error {
	r := info.Record
	size := r.Size.String()
	if size == "" {
		size = "-"
	}
	lease := "none"
	if r.Lease != nil {
		if r.Lease.Expired(time.Now().UTC()) {
			lease = fmt.Sprintf("%s (expired at %s)", r.Lease.Holder, r.Lease.ExpiresAt.UTC().Format(time.RFC3339))
		} else {
			lease = fmt.Sprintf("%s (expires at %s)", r.Lease.Holder, r.Lease.ExpiresAt.UTC().Format(time.RFC3339))
		}
	}

	lines := []string{
		fmt.Sprintf("Cluster:    %s", r.ClusterID),
		fmt.Sprintf("Provider:   %s", r.Provider),
		fmt.Sprintf("Region:     %s", r.Region),
		fmt.Sprintf("Access:     %s", r.Access),
		fmt.Sprintf("Size:       %s", size),
		fmt.Sprintf("Phase:      %s (version %d)", r.Phase, r.Version),
		fmt.Sprintf("Lease:      %s", lease),
		fmt.Sprintf("Created:    %s", r.CreatedAt.UTC().Format(time.RFC3339)),
		fmt.Sprintf("Updated:    %s", r.UpdatedAt.UTC().Format(time.RFC3339)),
	}
	if info.ArgoCD != nil {
		ctxName := info.ArgoCD.KubeContext
		if ctxName == "" {
			ctxName = "-"
		}
		lines = append(lines,
			"",
			"Argo CD Access:",
			fmt.Sprintf("  Endpoint:     %s", info.ArgoCD.Endpoint),
			fmt.Sprintf("  Username:     %s", info.ArgoCD.Username),
			fmt.Sprintf("  Password:     %s", info.ArgoCD.Password),
			fmt.Sprintf("  KubeContext:  %s", ctxName),
		)
	}
	for _, line := range lines {
		if _, err := fmt.Fprintln(w, line); err != nil {
			return fmt.Errorf("writing cluster info: %w", err)
		}
	}
	return nil
}
