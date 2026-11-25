// Package cli wires the g10kng cobra commands.
package cli

import (
	"fmt"
	"log/slog"
	"text/tabwriter"

	"github.com/IUCLabs/g10kng/internal/config"
	"github.com/IUCLabs/g10kng/internal/engine"
	"github.com/IUCLabs/g10kng/internal/logging"
	"github.com/spf13/cobra"
)

func NewRootCmd(version string) *cobra.Command {
	var (
		configPath string
		logFormat  string
		verbose    bool
		quiet      bool
	)
	root := &cobra.Command{
		Use:           "g10kng",
		Short:         "Atomic slot-based r10k replacement for Puppet environments",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	pf := root.PersistentFlags()
	pf.StringVar(&configPath, "config", config.DefaultPath, "path to r10k.yaml")
	pf.StringVar(&logFormat, "log-format", string(logging.Text), "log format on stderr: text or json")
	pf.BoolVarP(&verbose, "verbose", "v", false, "log debug detail")
	pf.BoolVarP(&quiet, "quiet", "q", false, "log only warnings and errors and print no results table")
	root.MarkFlagsMutuallyExclusive("verbose", "quiet")

	newEngine := func(cmd *cobra.Command, opts ...engine.Option) (*engine.Engine, error) {
		format, err := logging.ParseFormat(logFormat)
		if err != nil {
			return nil, err
		}
		cfg, err := config.Load(configPath)
		if err != nil {
			return nil, err
		}
		level := slog.LevelInfo
		switch {
		case verbose:
			level = slog.LevelDebug
		case quiet:
			level = slog.LevelWarn
		}
		log := logging.New(cmd.ErrOrStderr(), format, level)
		opts = append([]engine.Option{engine.WithLogger(log), engine.WithPreHooks(), engine.WithModules(), engine.WithPostHooks()}, opts...)
		return engine.New(cfg, opts...), nil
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
			if !quiet && len(results) > 0 {
				w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
				_, _ = fmt.Fprintln(w, "ENV\tACTION\tSLOT\tSHA")
				for _, r := range results {
					_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", r.Env, r.Action, slotString(r.Slot), shortSHA(r.SHA))
				}
				_ = w.Flush()
			}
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
			if !quiet && len(results) > 0 {
				w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
				_, _ = fmt.Fprintln(w, "TYPE\tNAME\tSLOT\tSHA")
				for _, r := range results {
					_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", r.Kind, r.Env, slotString(r.Slot), shortSHA(r.SHA))
				}
				_ = w.Flush()
			}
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
	if sha == "" {
		return "-"
	}
	return engine.ShortSHA(sha)
}
