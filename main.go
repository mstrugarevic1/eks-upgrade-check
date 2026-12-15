package main

import (
	"os"

	"github.com/mstrugarevic1/eks-upgrade-check/cmd"
)

func main() {
	os.Exit(cmd.Execute())
}
