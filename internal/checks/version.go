package checks

import (
	"fmt"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

// warnBefore is how early an upcoming end of standard support is reported.
const warnBefore = 90 * 24 * time.Hour

var versionCheck = Check{
	Name:  "Version and support",
	Needs: []cluster.Source{cluster.SourceEKSVersions},
	Run:   checkVersion,
}

func checkVersion(s *cluster.Snapshot) Result {
	info := s.Versions[s.Current]
	std, ext := awssdk.ToTime(info.EndOfStandardSupportDate), awssdk.ToTime(info.EndOfExtendedSupportDate)
	stdS, extS := std.Format(time.DateOnly), ext.Format(time.DateOnly)
	now := s.ScannedAt
	f := Finding{Level: Warn, Kind: "EKS", Name: s.Current, Docs: docsVersions}
	switch {
	case std.IsZero():
		return ok(s.Current + ", EKS returned no support dates")
	case !ext.IsZero() && now.After(ext):
		f.Message = "extended support ended " + extS
		f.Fix = "EKS upgrades clusters automatically after extended support ends. Upgrade now."
	case now.After(std):
		f.Message = fmt.Sprintf("in extended support since %s (extra cost), ends %s", stdS, extS)
		f.Fix = "Upgrade to a version in standard support. If that version is more than one minor away, repeat the upgrade one minor version at a time."
	case std.Sub(now) < warnBefore:
		f.Message = "standard support ends " + stdS
		f.Fix = "Plan the upgrade before standard support ends."
	default:
		return ok(fmt.Sprintf("%s, standard support until %s", s.Current, stdS))
	}
	return withFindings([]Finding{f}, "")
}
