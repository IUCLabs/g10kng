// Package cli wires the g10kng cobra commands.
package cli

import (
	"errors"
	"fmt"

	"github.com/IUCLabs/g10kng/internal/config"
	"github.com/spf13/cobra"
)

var ErrNotImplemented = errors.New("not implemented")

func NewRootCmd(version string) *cobra.Command {
	var configPath string
	root := &cobra.Command{
		Use:           "g10kng",
		Short:         "Atomic slot-based r10k replacement for Puppet environments",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&configPath, "config", config.DefaultPath, "path to r10k.yaml")

	stub := func(use, short string, args cobra.PositionalArgs) *cobra.Command {
		return &cobra.Command{
			Use:   use,
			Short: short,
			Args:  args,
			RunE: func(cmd *cobra.Command, _ []string) error {
				if _, err := config.Load(configPath); err != nil {
					return err
				}
				return fmt.Errorf("%s: %w", cmd.Name(), ErrNotImplemented)
			},
		}
	}
	root.AddCommand(
		stub("deploy [env...]", "Build and atomically swap in changed environments", cobra.ArbitraryArgs),
		stub("status", "Show current and retired slots per environment", cobra.NoArgs),
		stub("gc", "Remove expired retired slots and failed builds", cobra.NoArgs),
	)
	return root
}
