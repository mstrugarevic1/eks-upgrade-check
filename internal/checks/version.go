package checks

import (
	"context"
	"fmt"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/catalog"
)

// warnBefore is how early an upcoming end of support is reported.
const warnBefore = 90 * 24 * time.Hour

// VersionCheck reports how far behind the current version is and, on EKS, its support status.
type VersionCheck struct {
	meta
	now func() time.Time
}

func (c VersionCheck) Run(_ context.Context, sc *ScanContext) (*CheckResult, error) {
	rel := sc.Releases
	if sc.Provider == "eks" && rel.Err != nil {
		return nil, rel.Err
	}
	cur := catalog.MinorKey(sc.CurrentVersion)
	var findings []Finding

	source := "latest stable release"
	if sc.Provider == "eks" {
		source = "latest on EKS"
	}
	switch {
	case rel.Latest == nil:
		findings = append(findings, Finding{Severity: SeverityInfo, Resource: "Kubernetes " + cur, Message: fmt.Sprintf("could not determine the latest version: %v", rel.Err)})
	case rel.Latest.Minor() > sc.CurrentVersion.Minor():
		findings = append(findings, Finding{
			Severity: SeverityInfo,
			Resource: "Kubernetes " + cur,
			Message:  fmt.Sprintf("%s behind %s (%s)", minorVersions(int(rel.Latest.Minor()-sc.CurrentVersion.Minor())), catalog.MinorKey(rel.Latest), source),
		})
	}

	if sc.Provider == "eks" {
		findings = append(findings, c.eksSupport(cur, rel))
	}
	return newResult(findings), nil
}

func (c VersionCheck) eksSupport(cur string, rel Releases) Finding {
	f := Finding{Resource: "EKS " + cur}
	info := rel.EKS[cur]
	std, ext := awssdk.ToTime(info.EndOfStandardSupportDate), awssdk.ToTime(info.EndOfExtendedSupportDate)
	stdS, extS := std.Format(time.DateOnly), ext.Format(time.DateOnly)
	now := c.now()
	switch {
	case std.IsZero():
		f.Severity, f.Message = SeverityInfo, "EKS returned no support dates for this version"
	case !ext.IsZero() && now.After(ext):
		f.Severity, f.Message = SeverityHigh, "extended support ended "+extS
		f.Remediation = "EKS upgrades clusters automatically after extended support ends. Upgrade now."
	case now.After(std):
		f.Severity, f.Message = SeverityHigh, fmt.Sprintf("in extended support since %s (extra cost), ends %s", stdS, extS)
		f.Remediation = "Upgrade to a version in standard support."
	case std.Sub(now) < warnBefore:
		f.Severity, f.Message = SeverityMedium, "standard support ends "+stdS
		f.Remediation = "Plan the upgrade before standard support ends."
	default:
		f.Severity, f.Message = SeverityInfo, "standard support until "+stdS
	}
	return f
}
