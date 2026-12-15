package cmd

import (
	"fmt"
	"runtime"

	"github.com/spf13/cobra"
)

// Set at build time with -ldflags.
var (
	buildVersion = "dev"
	commit       = "none"
	date         = "unknown"
)

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version and build info",
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintf(cmd.OutOrStdout(), "eks-upgrade-check %s (commit %s, built %s, %s %s/%s)\n",
				buildVersion, commit, date, runtime.Version(), runtime.GOOS, runtime.GOARCH)
		},
	}
}
