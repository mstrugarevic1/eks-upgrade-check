package checks

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/version"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

// karpenterMinimum is the minimum Karpenter version per Kubernetes minor version.
// Source: https://karpenter.sh/docs/upgrading/compatibility/ (read 2026-12-18; the page
// starts at 1.31, older entries are from earlier versions of the page; it lists 1.37 as 1.15.x).
var karpenterMinimum = map[string]string{
	"1.25": "0.21.0",
	"1.26": "0.28.0",
	"1.27": "0.28.0",
	"1.28": "0.31.0",
	"1.29": "0.34.0",
	"1.30": "0.37.0",
	"1.31": "1.0.5",
	"1.32": "1.2.0",
	"1.33": "1.5.0",
	"1.34": "1.6.0",
	"1.35": "1.9.0",
	"1.36": "1.13.0",
	"1.37": "1.15.0",
}

// limitWarn is the share of a NodePool limit in use that is reported.
const limitWarn = 0.9

var karpenterCheck = Check{
	Name:  "Karpenter",
	Needs: []cluster.Source{cluster.SourceDeployments, cluster.SourceKarpenter},
	Run:   checkKarpenter,
}

// checkKarpenter compares the installed version to the minimum for the target and
// checks EC2NodeClass AMI selection and NodePool limits.
func checkKarpenter(s *cluster.Snapshot) Result {
	k := s.Karpenter
	if k == nil {
		return notUsed()
	}
	var findings []Finding
	ctrl := Finding{Level: Warn, Kind: "Deployment", Namespace: k.Namespace, Name: k.Name, Docs: docsKarpenter}
	v, err := version.ParseGeneric(k.Tag)
	minStr, known := karpenterMinimum[s.Target]
	switch {
	case err != nil:
		ctrl.Message = fmt.Sprintf("cannot parse Karpenter version from image tag %q", k.Tag)
		ctrl.Fix = "Find the installed version and compare it with the minimum for Kubernetes " + s.Target + " in the compatibility matrix."
		findings = append(findings, ctrl)
	case !known:
		ctrl.Message = "no Karpenter compatibility data for Kubernetes " + s.Target
		ctrl.Fix = "Check the minimum Karpenter version for " + s.Target + " in the compatibility matrix before the upgrade."
		findings = append(findings, ctrl)
	case v.LessThan(version.MustParseGeneric(minStr)):
		ctrl.Level = Block
		ctrl.Message = fmt.Sprintf("Karpenter %s; Kubernetes %s requires Karpenter %s or newer", VersionTag(k.Tag), s.Target, minStr)
		ctrl.Fix = "Upgrade Karpenter to " + minStr + " or newer before the control plane. Read the upgrade guide for every minor version in between; some change CRDs or IAM permissions."
		findings = append(findings, ctrl)
	}

	for _, nc := range k.NodeClasses {
		if NoAL2AMI(nc, s.Target) {
			findings = append(findings, Finding{
				Level:   Block,
				Kind:    "EC2NodeClass",
				Name:    nc.Name,
				Message: fmt.Sprintf("uses %s; EKS publishes no AL2 AMI for Kubernetes %s", strings.Join(nc.AMITerms, ", "), s.Target),
				Fix:     "Change amiSelectorTerms to AL2023 or Bottlerocket, such as alias al2023@latest, before the upgrade. Custom userData written for AL2 must be changed too.",
				Docs:    docsAL2,
			})
			continue
		}
		if !PinnedAMI(nc) {
			continue
		}
		findings = append(findings, Finding{
			Level:   Warn,
			Kind:    "EC2NodeClass",
			Name:    nc.Name,
			Message: "AMI is pinned; update it for Kubernetes " + s.Target,
			Fix:     "Karpenter keeps using this AMI after the upgrade. Select an AMI built for " + s.Target + ", or an alias such as al2023@latest. With @latest, nodes are also replaced when a new AMI is released.",
			Docs:    docsKarpenterAMI,
		})
	}

	for _, np := range k.NodePools {
		for _, name := range slices.Sorted(maps.Keys(np.Limits)) {
			limit, err := resource.ParseQuantity(np.Limits[name])
			if err != nil || limit.IsZero() || np.Used[name] == "" {
				continue
			}
			usage, err := resource.ParseQuantity(np.Used[name])
			if err != nil {
				continue
			}
			ratio := usage.AsApproximateFloat64() / limit.AsApproximateFloat64()
			if ratio < limitWarn {
				continue
			}
			findings = append(findings, Finding{
				Level:   Warn,
				Kind:    "NodePool",
				Name:    np.Name,
				Message: fmt.Sprintf("%s in use %s of limit %s (%.0f%%); drift replacement may stall", name, np.Used[name], np.Limits[name], ratio*100),
				Fix:     "Karpenter starts replacement nodes before it removes the old ones, and both count toward the limit. Raise spec.limits." + name + " before the upgrade.",
				Docs:    docsKarpenterLimit,
			})
		}
	}
	return withFindings(findings, fmt.Sprintf("%s, compatible with %s", VersionTag(k.Tag), s.Target))
}

// PinnedAMI reports whether an EC2NodeClass selects an AMI other than an @latest alias.
func PinnedAMI(nc cluster.EC2NodeClass) bool {
	if len(nc.AMITerms) == 0 {
		return false
	}
	for _, t := range nc.AMITerms {
		if !strings.HasSuffix(t, "@latest") {
			return true
		}
	}
	return false
}

// NoAL2AMI reports whether an EC2NodeClass uses an AL2 alias and the target has no
// AL2 AMI. 1.32 is the last version with one:
// https://docs.aws.amazon.com/eks/latest/userguide/eks-ami-deprecation-faqs.html
func NoAL2AMI(nc cluster.EC2NodeClass, target string) bool {
	return version.MustParseMajorMinor(target).GreaterThan(version.MajorMinor(1, 32)) &&
		slices.ContainsFunc(nc.AMITerms, func(t string) bool { return strings.HasPrefix(t, "al2@") })
}

// VersionTag shows an image tag as a version: "1.9.0" becomes "v1.9.0".
func VersionTag(tag string) string {
	if tag != "" && tag[0] >= '0' && tag[0] <= '9' {
		return "v" + tag
	}
	return tag
}
