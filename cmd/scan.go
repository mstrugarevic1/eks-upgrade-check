package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/checks"
	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
	"github.com/mstrugarevic1/eks-upgrade-check/internal/plan"
	"github.com/mstrugarevic1/eks-upgrade-check/internal/report"
)

type scanOptions struct {
	cluster.Options
	output  string
	timeout time.Duration
	verbose bool
}

func newScanCmd() *cobra.Command {
	o := &scanOptions{}
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Check whether an EKS cluster is ready for the next minor version",
		Long: `Checks an EKS cluster before a minor version upgrade and prints what blocks it, what to look at, and the upgrade steps with exact versions and aws eks commands.
It is read-only: it only calls Get, List and Describe APIs, and prints commands without running them.
Exit codes: 0 ready, 1 warnings only, 2 blockers, 3 a check could not run, the scan failed or the input is invalid.`,
		Example: `  # current context, target = current + 1
  eks-upgrade-check scan

  # explicit context and target
  eks-upgrade-check scan --context prod --target-version 1.35

  # JSON for CI
  eks-upgrade-check scan -o json > report.json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runScan(cmd, o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.Context, "context", "", "kubeconfig context (default: current context)")
	f.StringVar(&o.Target, "target-version", "", "target Kubernetes minor version, e.g. 1.35 (default: current + 1)")
	f.StringVar(&o.ClusterName, "cluster", "", "EKS cluster name, when the kubeconfig cluster is not an EKS ARN or an eksctl name")
	f.StringVar(&o.Region, "region", "", "AWS region, when the kubeconfig cluster is not an EKS ARN or an eksctl name")
	f.StringVarP(&o.output, "output", "o", "terminal", "output format: terminal or json")
	f.DurationVar(&o.timeout, "timeout", 5*time.Minute, "timeout for the whole scan")
	f.BoolVarP(&o.verbose, "verbose", "v", false, "log every API call and its duration to stderr")
	return cmd
}

func runScan(cmd *cobra.Command, o *scanOptions) error {
	if o.output != "terminal" && o.output != "json" {
		return fmt.Errorf("--output must be terminal or json, got %q", o.output)
	}
	if o.Target != "" {
		if err := cluster.ValidateTarget(o.Target); err != nil {
			return err
		}
	}
	level := slog.LevelWarn
	if o.verbose {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	ctx, cancel := context.WithTimeout(cmd.Context(), o.timeout)
	defer cancel()
	s, err := cluster.Collect(ctx, o.Options)
	if err != nil {
		return err
	}

	var rep *report.Report
	if s.Target == "" {
		rep = report.New(s, nil, nil, nil)
	} else {
		results := checks.Run(s)
		steps, downtime := plan.Build(s, results)
		rep = report.New(s, results, steps, downtime)
	}

	out := cmd.OutOrStdout()
	if o.output == "json" {
		if err := report.JSON(out, rep); err != nil {
			return err
		}
	} else {
		report.Terminal(out, rep)
	}
	exitCode = rep.ExitCode
	return nil
}
