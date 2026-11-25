// Package cli wires the g10kng cobra commands.
package cli

import (
	"fmt"
	"log/slog"
	"text/tabwriter"

	"github.com/IUCLabs/g10kng/internal/config"
	"github.com/IUCLabs/g10kng/internal/engine"
	"github.com/spf13/cobra"
)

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

	newEngine := func(cmd *cobra.Command, opts ...engine.Option) (*engine.Engine, error) {
		cfg, err := config.Load(configPath)
		if err != nil {
			return nil, err
		}
		log := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), nil))
		opts = append([]engine.Option{engine.WithLogger(log), engine.WithPreHooks(), engine.WithModules(), engine.WithPostHooks()}, opts...)
		return engine.New(cfg, opts...), nil
	}
	printResults := func(cmd *cobra.Command, results []engine.Result) {
		w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
		for _, r := range results {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", r.Env, r.Action, slotString(r.Slot), shortSHA(r.SHA))
		}
		_ = w.Flush()
	}

	var noGC bool

	deploy := &cobra.Command{
		Use:   "deploy [env...]",
		Short: "Build and atomically swap in changed environments",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var opts []engine.Option
			if noGC {
				opts = append(opts, engine.WithoutGC())
			}
			e, err := newEngine(cmd, opts...)
			if err != nil {
				return err
			}
			results, err := e.Deploy(cmd.Context(), args)
			printResults(cmd, results)
			return err
		},
	}
	deploy.Flags().BoolVar(&noGC, "no-gc", false, "skip garbage collection after the deploy")

	status := &cobra.Command{
		Use:   "status",
		Short: "Show current and retired slots per environment",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			e, err := newEngine(cmd)
			if err != nil {
				return err
			}
			rows, err := e.Status()
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "ENV\tSLOT\tSHA\tSTATE\tTARGET")
			for _, r := range rows {
				target := r.Target
				if target == "" {
					target = "-"
				}
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.Env, slotString(r.Slot), shortSHA(r.SHA), r.State, target)
			}
			return w.Flush()
		},
	}

	gc := &cobra.Command{
		Use:   "gc",
		Short: "Remove expired retired slots and failed builds",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			e, err := newEngine(cmd)
			if err != nil {
				return err
			}
			results, err := e.GC(cmd.Context())
			printResults(cmd, results)
			return err
		},
	}

	root.AddCommand(deploy, status, gc)
	return root
}

func slotString(n int) string {
	if n == 0 {
		return "-"
	}
	return fmt.Sprint(n)
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	if sha == "" {
		return "-"
	}
	return sha
}
