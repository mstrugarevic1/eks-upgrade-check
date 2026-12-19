package checks

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/version"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

var addonsCheck = Check{
	Name:  "Add-ons",
	Needs: []cluster.Source{cluster.SourceAddons},
	Run:   checkAddons,
}

// checkAddons checks managed add-on health and self-managed core add-on versions.
// Managed add-on compatibility is covered by Upgrade Insights.
func checkAddons(s *cluster.Snapshot) Result {
	var findings []Finding
	for _, a := range s.Addons {
		if a.Status != "ACTIVE" {
			findings = append(findings, Finding{
				Level:   Warn,
				Kind:    "Add-on",
				Name:    a.Name,
				Message: "add-on status " + a.Status,
				Fix:     "Run aws eks describe-addon --cluster-name " + s.ClusterName + " --addon-name " + a.Name + " and fix the issues under health before the upgrade.",
				Docs:    docsUpdateAddon,
			})
		}
	}
	for _, a := range s.SelfManagedAddons {
		f := Finding{Level: Warn, Kind: "Self-managed add-on", Docs: docsAddons, Name: strings.TrimSpace(a.Name + " " + a.Tag)}
		if _, err := version.ParseGeneric(a.Tag); err != nil {
			f.Message, f.Fix = "cannot parse version from image tag", "Check compatibility with Kubernetes "+s.Target+" manually."
			findings = append(findings, f)
			continue
		}
		if !slices.ContainsFunc(a.Compatible, func(v string) bool { return addonBase(v) == addonBase(a.Tag) }) {
			f.Message = "version is not listed as compatible with Kubernetes " + s.Target
			f.Fix = fmt.Sprintf("EKS does not update self-managed add-ons. Update the image (default for %s: %s).", s.Target, a.Default)
			findings = append(findings, f)
		}
	}
	return withFindings(findings, fmt.Sprintf("%d managed, %d self-managed, all compatible", len(s.Addons), len(s.SelfManagedAddons)))
}

// addonBase strips build suffixes: v1.31.2-minimal-eksbuild.3 and v1.31.2-eksbuild.1 both become v1.31.2.
func addonBase(v string) string {
	base, _, _ := strings.Cut(v, "-")
	return base
}
