package checks

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/util/version"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/catalog"
)

// warnBefore is how early an upcoming end of support is reported.
const warnBefore = 90 * 24 * time.Hour

// VersionCheck reports the current version's support status.
type VersionCheck struct {
	meta
	now func() time.Time
}

func (c VersionCheck) Run(_ context.Context, sc *ScanContext) (*CheckResult, error) {
	cur := catalog.MinorKey(sc.CurrentVersion)
	var findings []Finding

	latest := version.MustParseMajorMinor(catalog.Default.Latest)
	if latest.Minor() > sc.CurrentVersion.Minor() {
		findings = append(findings, Finding{
			Severity: SeverityInfo,
			Resource: "Kubernetes " + cur,
			Message:  fmt.Sprintf("%s behind %s (latest in catalog)", minorVersions(int(latest.Minor()-sc.CurrentVersion.Minor())), catalog.Default.Latest),
		})
	}

	support, ok := catalog.Default.Versions[cur]
	if !ok {
		findings = append(findings, Finding{Severity: SeverityInfo, Resource: "Kubernetes " + cur, Message: "no support dates in catalog for this version"})
		return newResult(findings), nil
	}

	if sc.Provider == "eks" {
		findings = append(findings, c.eksSupport(cur, support))
	} else {
		findings = append(findings, c.upstreamSupport(cur, support))
	}
	return newResult(findings), nil
}

func (c VersionCheck) eksSupport(cur string, s catalog.Support) Finding {
	f := Finding{Resource: "EKS " + cur}
	std, _ := catalog.ParseDate(s.EKSStandardEnd)
	ext, _ := catalog.ParseDate(s.EKSExtendedEnd)
	now := c.now()
	switch {
	case std.IsZero():
		f.Severity, f.Message = SeverityInfo, "no EKS support dates in catalog for this version"
	case !ext.IsZero() && now.After(ext):
		f.Severity, f.Message = SeverityHigh, "extended support ended "+s.EKSExtendedEnd
		f.Remediation = "EKS upgrades clusters automatically after extended support ends. Upgrade now."
	case now.After(std):
		f.Severity, f.Message = SeverityHigh, fmt.Sprintf("in extended support since %s (extra cost), ends %s", s.EKSStandardEnd, s.EKSExtendedEnd)
		f.Remediation = "Upgrade to a version in standard support."
	case std.Sub(now) < warnBefore:
		f.Severity, f.Message = SeverityMedium, "standard support ends "+s.EKSStandardEnd
		f.Remediation = "Plan the upgrade before standard support ends."
	default:
		f.Severity, f.Message = SeverityInfo, "standard support until "+s.EKSStandardEnd
	}
	return f
}

func (c VersionCheck) upstreamSupport(cur string, s catalog.Support) Finding {
	f := Finding{Resource: "Kubernetes " + cur}
	eol, _ := catalog.ParseDate(s.UpstreamEOL)
	now := c.now()
	switch {
	case eol.IsZero():
		f.Severity, f.Message = SeverityInfo, "no upstream end-of-life date in catalog for this version"
	case now.After(eol):
		f.Severity, f.Message = SeverityHigh, "upstream end of life since "+s.UpstreamEOL+" (no more patch releases)"
		f.Remediation = "Upgrade to a supported minor version."
	case eol.Sub(now) < warnBefore:
		f.Severity, f.Message = SeverityMedium, "upstream end of life on "+s.UpstreamEOL
		f.Remediation = "Plan the upgrade before end of life."
	default:
		f.Severity, f.Message = SeverityInfo, "upstream support until "+s.UpstreamEOL
	}
	return f
}
