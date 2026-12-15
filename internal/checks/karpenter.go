package checks

import (
	"context"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/version"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/catalog"
)

// KarpenterCheck compares the installed Karpenter version to the minimum for the target.
type KarpenterCheck struct{ meta }

func (KarpenterCheck) Run(ctx context.Context, sc *ScanContext) (*CheckResult, error) {
	if sc.Provider != "eks" {
		return skipped("requires --provider=eks"), nil
	}
	deps, err := sc.KubeClient.Clientset.AppsV1().Deployments("").List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=karpenter"})
	if err != nil {
		return nil, fmt.Errorf("list deployments: %w", err)
	}
	if len(deps.Items) == 0 {
		return skipped("Karpenter not installed"), nil
	}

	target := catalog.MinorKey(sc.TargetVersion)
	minStr, ok := catalog.Default.Karpenter[target]
	var findings []Finding
	for _, d := range deps.Items {
		if len(d.Spec.Template.Spec.Containers) == 0 {
			continue
		}
		tag := imageTag(d.Spec.Template.Spec.Containers[0].Image)
		res := fmt.Sprintf("Karpenter %s (%s/%s)", tag, d.Namespace, d.Name)
		v, err := version.ParseGeneric(tag)
		switch {
		case err != nil:
			findings = append(findings, Finding{Severity: SeverityLow, Resource: res, Message: "cannot parse Karpenter version from image tag", Remediation: "Check compatibility manually: https://karpenter.sh/docs/upgrading/compatibility/"})
		case !ok:
			findings = append(findings, Finding{Severity: SeverityInfo, Resource: res, Message: "no Karpenter compatibility data in catalog for Kubernetes " + target})
		case v.LessThan(version.MustParseGeneric(minStr)):
			findings = append(findings, Finding{
				Severity:    SeverityBlock,
				Resource:    res,
				Message:     fmt.Sprintf("Kubernetes %s requires Karpenter %s or newer", target, minStr),
				Remediation: "Upgrade Karpenter before the control plane.",
			})
		}
	}
	return newResult(findings), nil
}

// imageTag returns the tag of an image reference, ignoring any digest.
func imageTag(image string) string {
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		return image[i+1:]
	}
	return ""
}
