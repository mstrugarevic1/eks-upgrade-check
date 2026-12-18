package checks

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/version"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/catalog"
)

// KarpenterCheck compares the installed Karpenter version to the minimum for the target
// and checks EC2NodeClass AMI selection and NodePool limits.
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
	nc, err := ec2NodeClasses(ctx, sc, target)
	if err != nil {
		return nil, err
	}
	np, err := nodePoolLimits(ctx, sc)
	if err != nil {
		return nil, err
	}
	return newResult(append(append(findings, nc...), np...)), nil
}

var nodePoolGVR = schema.GroupVersionResource{Group: "karpenter.sh", Version: "v1", Resource: "nodepools"}

// limitWarn is the share of a NodePool limit in use that is reported.
const limitWarn = 0.9

// nodePoolLimits reports NodePools close to spec.limits. Replacement nodes count
// against the limits, so drift replacement can stall there.
func nodePoolLimits(ctx context.Context, sc *ScanContext) ([]Finding, error) {
	list, err := sc.KubeClient.Dynamic.Resource(nodePoolGVR).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil // Karpenter v1 CRD not installed
	}
	if err != nil {
		return nil, fmt.Errorf("list nodepools: %w", err)
	}
	var findings []Finding
	for _, item := range list.Items {
		limits, _, _ := unstructured.NestedMap(item.Object, "spec", "limits")
		used, _, _ := unstructured.NestedMap(item.Object, "status", "resources")
		for _, name := range slices.Sorted(maps.Keys(limits)) {
			limit, err := resource.ParseQuantity(fmt.Sprint(limits[name]))
			if err != nil || limit.IsZero() || used[name] == nil {
				continue
			}
			usage, err := resource.ParseQuantity(fmt.Sprint(used[name]))
			if err != nil {
				continue
			}
			ratio := usage.AsApproximateFloat64() / limit.AsApproximateFloat64()
			if ratio < limitWarn {
				continue
			}
			findings = append(findings, Finding{
				Severity:    SeverityMedium,
				Resource:    "NodePool/" + item.GetName(),
				Message:     fmt.Sprintf("%s in use %s of limit %s (%.0f%%); drift replacement may stall", name, fmt.Sprint(used[name]), fmt.Sprint(limits[name]), ratio*100),
				Remediation: "Raise spec.limits before the upgrade so replacement nodes can launch.",
			})
		}
	}
	return findings, nil
}

var ec2NodeClassGVR = schema.GroupVersionResource{Group: "karpenter.k8s.aws", Version: "v1", Resource: "ec2nodeclasses"}

// ec2NodeClasses reports whether each EC2NodeClass picks up an AMI for the target version.
func ec2NodeClasses(ctx context.Context, sc *ScanContext, target string) ([]Finding, error) {
	list, err := sc.KubeClient.Dynamic.Resource(ec2NodeClassGVR).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil // Karpenter v1 CRD not installed
	}
	if err != nil {
		return nil, fmt.Errorf("list ec2nodeclasses: %w", err)
	}
	var findings []Finding
	for _, item := range list.Items {
		terms, _, _ := unstructured.NestedSlice(item.Object, "spec", "amiSelectorTerms")
		if len(terms) == 0 {
			continue
		}
		pinned := false
		for _, t := range terms {
			m, _ := t.(map[string]any)
			if alias, _ := m["alias"].(string); !strings.HasSuffix(alias, "@latest") {
				pinned = true
			}
		}
		f := Finding{Resource: "EC2NodeClass/" + item.GetName()}
		if pinned {
			f.Severity, f.Message = SeverityMedium, "AMI is pinned; update it for Kubernetes "+target
			f.Remediation = "Use an alias such as al2023@latest, or select an AMI built for " + target + "."
		} else {
			f.Severity, f.Message, f.Plan = SeverityInfo, "AMI follows the control plane version; nodes are replaced by drift after the upgrade", true
		}
		findings = append(findings, f)
	}
	return findings, nil
}

// imageTag returns the tag of an image reference, ignoring any digest.
func imageTag(image string) string {
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		return image[i+1:]
	}
	return ""
}
