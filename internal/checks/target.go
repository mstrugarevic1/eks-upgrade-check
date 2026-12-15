package checks

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/util/version"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/catalog"
)

// TargetCheck validates that the target is exactly one minor version ahead.
type TargetCheck struct{ meta }

func (TargetCheck) Run(_ context.Context, sc *ScanContext) (*CheckResult, error) {
	cur, tgt := sc.CurrentVersion, sc.TargetVersion
	res := "target " + catalog.MinorKey(tgt)
	var findings []Finding

	switch {
	case tgt.Major() != cur.Major() || tgt.Minor() <= cur.Minor():
		findings = append(findings, Finding{
			Severity:    SeverityBlock,
			Resource:    res,
			Message:     fmt.Sprintf("target is not newer than current version %s", catalog.MinorKey(cur)),
			Remediation: "Pass a newer --target-version.",
		})
	case tgt.Minor() > cur.Minor()+1:
		next := catalog.MinorKey(version.MajorMinor(cur.Major(), cur.Minor()+1))
		findings = append(findings, Finding{
			Severity:    SeverityBlock,
			Resource:    res,
			Message:     "control plane upgrades go one minor version at a time",
			Remediation: "Upgrade to " + next + " first.",
		})
	}

	if latest := sc.Releases.Latest; latest != nil && tgt.GreaterThan(latest) {
		msg := "target is newer than the latest stable release (" + catalog.MinorKey(latest) + ")"
		if sc.Provider == "eks" {
			msg = "target is newer than the latest version on EKS (" + catalog.MinorKey(latest) + ")"
		}
		findings = append(findings, Finding{
			Severity:    SeverityMedium,
			Resource:    res,
			Message:     msg,
			Remediation: "Verify the target version is released.",
		})
	}
	return newResult(findings), nil
}
