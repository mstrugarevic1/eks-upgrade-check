package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/fatih/color"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/util/version"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/catalog"
	"github.com/mstrugarevic1/eks-upgrade-check/internal/engine"
	"github.com/mstrugarevic1/eks-upgrade-check/internal/legacy/checks"
	"github.com/mstrugarevic1/eks-upgrade-check/internal/legacy/report"
	"github.com/mstrugarevic1/eks-upgrade-check/pkg/aws"
	"github.com/mstrugarevic1/eks-upgrade-check/pkg/kube"
)

type scanOptions struct {
	context       string
	contexts      []string
	allContexts   bool
	provider      string
	targetVersion string
	output        string
	timeout       time.Duration
	checkTimeout  time.Duration
	workers       int
	noColor       bool
	eksCluster    string
	region        string
	verbose       bool
}

func newScanCmd() *cobra.Command {
	o := &scanOptions{}
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Scan clusters for upgrade blockers (read-only)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runScan(cmd, o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.context, "context", "", "kubeconfig context to scan (default: current context)")
	f.StringSliceVar(&o.contexts, "contexts", nil, "comma-separated kubeconfig contexts to scan")
	f.BoolVar(&o.allContexts, "all-contexts", false, "scan all kubeconfig contexts")
	f.StringVar(&o.provider, "provider", "", `cloud provider checks to enable: "eks"`)
	f.StringVar(&o.targetVersion, "target-version", "", "target Kubernetes version, e.g. 1.31 (default: current+1)")
	f.StringVarP(&o.output, "output", "o", "terminal", "output format: terminal, json, html")
	f.DurationVar(&o.timeout, "timeout", 5*time.Minute, "global scan timeout")
	f.DurationVar(&o.checkTimeout, "check-timeout", 30*time.Second, "per-check timeout")
	f.IntVar(&o.workers, "workers", 4, "parallel check workers")
	f.BoolVar(&o.noColor, "no-color", false, "disable colored output")
	f.StringVar(&o.eksCluster, "eks-cluster", "", "EKS cluster name, when it cannot be read from the kubeconfig")
	f.StringVar(&o.region, "region", "", "AWS region, when it cannot be read from the kubeconfig")
	f.BoolVarP(&o.verbose, "verbose", "v", false, "debug logging to stderr")
	cmd.MarkFlagsMutuallyExclusive("context", "contexts", "all-contexts")
	return cmd
}

func runScan(cmd *cobra.Command, o *scanOptions) error {
	if o.provider != "" && o.provider != "eks" {
		return fmt.Errorf(`--provider must be "eks" or empty, got %q`, o.provider)
	}
	if o.output != "terminal" && o.output != "json" && o.output != "html" {
		return fmt.Errorf("--output must be terminal, json or html, got %q", o.output)
	}
	if o.targetVersion != "" {
		if _, err := version.ParseGeneric(o.targetVersion); err != nil {
			return fmt.Errorf("--target-version: %w", err)
		}
	}
	if o.workers < 1 {
		return fmt.Errorf("--workers must be at least 1")
	}
	if o.noColor {
		color.NoColor = true
	}

	level := slog.LevelWarn
	if o.verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	names := []string{o.context}
	switch {
	case len(o.contexts) > 0:
		names = o.contexts
	case o.allContexts:
		all, err := kube.Contexts()
		if err != nil {
			return err
		}
		if len(all) == 0 {
			return fmt.Errorf("no contexts in kubeconfig")
		}
		names = all
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), o.timeout)
	defer cancel()

	var reports []*engine.Report
	for _, name := range names {
		reports = append(reports, scanCluster(ctx, name, o, logger))
	}

	out := cmd.OutOrStdout()
	switch o.output {
	case "json":
		if err := report.JSON(out, reports); err != nil {
			return err
		}
	case "html":
		if err := report.HTML(out, reports); err != nil {
			return err
		}
	default:
		report.Terminal(out, reports)
	}
	exitCode = engine.ExitCode(reports)
	return nil
}

func scanCluster(ctx context.Context, name string, o *scanOptions, logger *slog.Logger) *engine.Report {
	rep := &engine.Report{Context: name, Provider: o.provider, ScannedAt: time.Now().UTC()}
	defer rep.Finish()

	kc, err := kube.New(name)
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	rep.Context, rep.Cluster = kc.Context, kc.Cluster

	sv, err := kc.Clientset.Discovery().ServerVersion()
	if err != nil {
		rep.Error = "connect to cluster: " + err.Error()
		return rep
	}
	cur, err := version.ParseGeneric(sv.GitVersion)
	if err != nil {
		rep.Error = "parse server version: " + err.Error()
		return rep
	}
	cur = version.MajorMinor(cur.Major(), cur.Minor())
	tgt := version.MajorMinor(cur.Major(), cur.Minor()+1)
	if o.targetVersion != "" {
		t := version.MustParseGeneric(o.targetVersion) // validated in runScan
		tgt = version.MajorMinor(t.Major(), t.Minor())
	}
	rep.CurrentVersion, rep.TargetVersion = catalog.MinorKey(cur), catalog.MinorKey(tgt)

	sc := &checks.ScanContext{
		KubeClient:     kc,
		CurrentVersion: cur,
		TargetVersion:  tgt,
		Provider:       o.provider,
		Logger:         logger.With("context", kc.Context),
	}
	if o.provider == "eks" {
		clusterName, region, _ := aws.ParseClusterName(kc.Cluster)
		if o.eksCluster != "" {
			clusterName = o.eksCluster
		}
		if o.region != "" {
			region = o.region
		}
		if clusterName == "" || region == "" {
			sc.AWSError = fmt.Errorf("cannot read EKS cluster name and region from kubeconfig cluster %q; pass --eks-cluster and --region", kc.Cluster)
		} else {
			rep.Cluster = clusterName
			sc.AWSClient, sc.AWSError = aws.New(ctx, clusterName, region)
		}
	}

	sc.Releases = checks.LoadReleases(ctx, sc, checks.StableURL)
	rep.Results = engine.Run(ctx, sc, checks.All(), engine.Options{Workers: o.workers, CheckTimeout: o.checkTimeout})
	return rep
}
