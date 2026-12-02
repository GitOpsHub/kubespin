package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/GitOpsHub/kubespin/internal/core"
	"github.com/GitOpsHub/kubespin/internal/registry"
)

func newListCommand() *cobra.Command {
	var (
		provider string
		phase    string
		output   string
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List clusters recorded in the cluster registry",
		Long: `list queries the Postgres cluster registry (KUBESPIN_REGISTRY_DSN) and prints
every registered cluster along with its provider, region, access mode, size,
current phase, and active lease (if any).

list is strictly read-only: it never runs schema migrations or calls any cloud
API. The registry is a resume log for apply and delete rather than a live
cloud inventory.`,
		Example: `  # List every registered cluster
  kubespin list

  # Filter by provider and phase
  kubespin list --provider aws --phase ready

  # Output as JSON
  kubespin list --output json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			filter, err := buildListFilter(provider, phase)
			if err != nil {
				return err
			}
			if err := validateListOutput(output); err != nil {
				return err
			}

			_, reg, err := registryReadOnlyPrereqs(cmd)
			if err != nil {
				return err
			}
			defer closeRegistry(reg)

			records, err := reg.List(cmd.Context(), filter)
			if err != nil {
				return fmt.Errorf("listing clusters: %w", err)
			}

			return writeListOutput(cmd.OutOrStdout(), records, output)
		},
	}

	fs := cmd.Flags()
	fs.StringVar(&provider, "provider", "", "filter by cloud provider: aws, gcp, or azure")
	fs.StringVar(&phase, "phase", "", "filter by phase: pending, cluster-created, repo-pushed, argocd-installed, ready, decommissioning, decommissioned")
	fs.StringVarP(&output, "output", "o", "table", "output format: table, json, or yaml")
	return cmd
}

func buildListFilter(provider, phase string) (registry.Filter, error) {
	var filter registry.Filter
	if provider != "" {
		p := core.Provider(strings.ToLower(strings.TrimSpace(provider)))
		if !p.Valid() {
			return registry.Filter{}, fmt.Errorf("%w: provider %q must be one of aws, gcp, azure", core.ErrInvalidSpec, provider)
		}
		filter.Provider = p
	}
	if phase != "" {
		ph := core.Phase(strings.ToLower(strings.TrimSpace(phase)))
		if !ph.Valid() {
			return registry.Filter{}, fmt.Errorf("%w: unknown phase %q", core.ErrInvalidSpec, phase)
		}
		filter.Phase = ph
	}
	return filter, nil
}

func validateListOutput(output string) error {
	switch output {
	case "table", "json", "yaml":
		return nil
	default:
		return fmt.Errorf("%w: output %q must be table, json, or yaml", ErrConfig, output)
	}
}

func writeListOutput(w io.Writer, records []registry.Record, format string) error {
	switch format {
	case "json":
		if records == nil {
			records = []registry.Record{}
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(records); err != nil {
			return fmt.Errorf("encoding cluster list as json: %w", err)
		}
		return nil
	case "yaml":
		if records == nil {
			records = []registry.Record{}
		}
		raw, err := yaml.Marshal(records)
		if err != nil {
			return fmt.Errorf("encoding cluster list as yaml: %w", err)
		}
		if _, err := w.Write(raw); err != nil {
			return fmt.Errorf("writing cluster list: %w", err)
		}
		return nil
	default:
		return writeListTable(w, records)
	}
}

func writeListTable(w io.Writer, records []registry.Record) error {
	if len(records) == 0 {
		if _, err := fmt.Fprintln(w, "No clusters registered."); err != nil {
			return fmt.Errorf("writing empty cluster list: %w", err)
		}
		return nil
	}

	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	if _, err := fmt.Fprintln(tw, "CLUSTER ID\tPROVIDER\tREGION\tACCESS\tSIZE\tPHASE\tLEASE\tUPDATED"); err != nil {
		return fmt.Errorf("writing table header: %w", err)
	}
	now := time.Now().UTC()
	for _, r := range records {
		lease := "-"
		if r.Lease != nil && !r.Lease.Expired(now) {
			lease = r.Lease.Holder
		}
		size := r.Size.String()
		if size == "" {
			size = "-"
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.ClusterID, r.Provider, r.Region, r.Access, size, r.Phase,
			lease, r.UpdatedAt.UTC().Format(time.RFC3339),
		); err != nil {
			return fmt.Errorf("writing table row: %w", err)
		}
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("flushing cluster table: %w", err)
	}
	return nil
}
