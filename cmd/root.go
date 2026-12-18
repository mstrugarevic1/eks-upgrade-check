// Package cmd contains the CLI commands.
package cmd

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

// exitCode is set by the scan command; input and setup errors exit with 3.
var exitCode int

// Execute runs the CLI and returns the process exit code.
func Execute() int {
	root := &cobra.Command{
		Use:           "eks-upgrade-check",
		Short:         "Read-only EKS upgrade readiness check",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(newScanCmd(), newVersionCmd())
	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err) // one line, no report
		return 3
	}
	return exitCode
}
