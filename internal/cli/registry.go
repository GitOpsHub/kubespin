package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/GitOpsHub/kubespin/internal/registry"
)

// openRegistry opens the Postgres registry. A variable so CLI tests can
// substitute an in-memory registry without needing a live Postgres instance.
var openRegistry = func(ctx context.Context, dsn string, opts ...registry.Option) (registry.Registry, error) {
	return registry.NewPostgres(ctx, dsn, opts...)
}

// registryPrereqs resolves the config and connects to the cluster registry —
// the two things every command that talks to the registry needs before it can
// do anything else, shared by apply and delete.
func registryPrereqs(cmd *cobra.Command) (*Config, registry.Registry, error) {
	return openRegistryWithOptions(cmd, false)
}

// registryReadOnlyPrereqs connects to the cluster registry without running
// schema migrations, for read-only inspection commands (list, info).
func registryReadOnlyPrereqs(cmd *cobra.Command) (*Config, registry.Registry, error) {
	return openRegistryWithOptions(cmd, true)
}

func openRegistryWithOptions(cmd *cobra.Command, readOnly bool) (*Config, registry.Registry, error) {
	ctx := cmd.Context()

	cfg, ok := ConfigFrom(ctx)
	if !ok {
		return nil, nil, errors.New("configuration was not resolved")
	}
	if cfg.Registry.DSN == "" {
		return nil, nil, fmt.Errorf("%w: the Postgres registry DSN is required (KUBESPIN_REGISTRY_DSN)", ErrConfig)
	}

	opts := []registry.Option{registry.WithLogger(LoggerFrom(ctx))}
	if cfg.DryRun || readOnly {
		// A dry run or read-only command is strictly read-only, schema
		// included: no CREATE/ALTER against the operator's database.
		opts = append(opts, registry.WithoutMigrations())
	}
	reg, err := openRegistry(ctx, cfg.Registry.DSN, opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to the cluster registry: %w", err)
	}
	return cfg, reg, nil
}

func closeRegistry(reg registry.Registry) {
	if c, ok := reg.(io.Closer); ok {
		_ = c.Close()
	}
}
