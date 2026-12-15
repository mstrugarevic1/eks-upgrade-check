// Package cmd contains the CLI commands.
package cmd

import (
	"github.com/spf13/cobra"
)

// exitCode is set by the scan command; flag and setup errors exit with 3.
var exitCode int

// Execute runs the CLI and returns the process exit code.
func Execute() int {
	root := &cobra.Command{
		Use:           "eks-upgrade-check",
		Short:         "Read-only Kubernetes/EKS upgrade readiness checks",
		SilenceUsage:  true,
		SilenceErrors: false,
	}
	root.AddCommand(newScanCmd(), newVersionCmd())
	if err := root.Execute(); err != nil {
		return 3
	}
	return exitCode
}
