package checks

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// PDBCheck finds what blocks node drains or breaks during them: PDBs that allow no
// disruptions, pods covered by several PDBs, pods without a controller and
// single-replica workloads.
type PDBCheck struct{ meta }

func (PDBCheck) Run(ctx context.Context, sc *ScanContext) (*CheckResult, error) {
	pdbs, err := sc.KubeClient.Clientset.PolicyV1().PodDisruptionBudgets("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list poddisruptionbudgets: %w", err)
	}
	var findings []Finding
	for _, p := range pdbs.Items {
		if p.Status.ExpectedPods == 0 || p.Status.DisruptionsAllowed > 0 {
			continue
		}
		rule := "PDB"
		switch {
		case p.Spec.MinAvailable != nil:
			rule = "minAvailable=" + p.Spec.MinAvailable.String()
		case p.Spec.MaxUnavailable != nil:
			rule = "maxUnavailable=" + p.Spec.MaxUnavailable.String()
		}
		findings = append(findings, Finding{
			Severity:    SeverityBlock,
			Resource:    "PodDisruptionBudget/" + p.Name,
			Namespace:   p.Namespace,
			Message:     fmt.Sprintf("%s with %d healthy of %d expected pods allows 0 disruptions", rule, p.Status.CurrentHealthy, p.Status.ExpectedPods),
			Remediation: "Relax the PDB or add replicas before the upgrade.",
		})
	}
	more, err := drainRisks(ctx, sc, pdbs.Items)
	if err != nil {
		return nil, err
	}
	return newResult(append(findings, more...)), nil
}

// pdbSelector is a PDB with its parsed selector.
type pdbSelector struct {
	name, namespace string
	selector        labels.Selector
	blocking        bool // allows 0 disruptions; already reported as BLOCK
}

func (p pdbSelector) matches(namespace string, l map[string]string) bool {
	return p.namespace == namespace && p.selector.Matches(labels.Set(l))
}

func drainRisks(ctx context.Context, sc *ScanContext, pdbs []policyv1.PodDisruptionBudget) ([]Finding, error) {
	cs := sc.KubeClient.Clientset
	var sels []pdbSelector
	for _, p := range pdbs {
		sel, err := metav1.LabelSelectorAsSelector(p.Spec.Selector)
		if err != nil {
			continue
		}
		sels = append(sels, pdbSelector{p.Name, p.Namespace, sel, p.Status.ExpectedPods > 0 && p.Status.DisruptionsAllowed == 0})
	}

	pods, err := cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}
	var findings []Finding
	for _, pod := range pods.Items {
		if !drainable(pod) {
			continue
		}
		var names []string
		for _, s := range sels {
			if s.matches(pod.Namespace, pod.Labels) {
				names = append(names, s.name)
			}
		}
		if len(names) > 1 {
			findings = append(findings, Finding{
				Severity:    SeverityBlock,
				Resource:    "Pod/" + pod.Name,
				Namespace:   pod.Namespace,
				Message:     fmt.Sprintf("covered by %d PodDisruptionBudgets (%s); the eviction API refuses to evict it", len(names), strings.Join(names, ", ")),
				Remediation: "Change the PDB selectors so each pod is covered by one PDB.",
			})
		}
		if len(pod.OwnerReferences) == 0 {
			findings = append(findings, Finding{
				Severity:    SeverityMedium,
				Resource:    "Pod/" + pod.Name,
				Namespace:   pod.Namespace,
				Message:     "pod has no controller; a drain deletes it and nothing recreates it",
				Remediation: "Run it as a Deployment, StatefulSet or Job, or recreate it after the upgrade.",
			})
		}
	}

	deps, err := cs.AppsV1().Deployments("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list deployments: %w", err)
	}
	sts, err := cs.AppsV1().StatefulSets("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list statefulsets: %w", err)
	}
	single := func(kind, name, namespace string, replicas *int32, l map[string]string) {
		if replicas != nil && *replicas != 1 { // nil defaults to 1
			return
		}
		for _, s := range sels {
			if s.blocking && s.matches(namespace, l) {
				return
			}
		}
		findings = append(findings, Finding{
			Severity:  SeverityInfo,
			Resource:  kind + "/" + name,
			Namespace: namespace,
			Message:   "1 replica: unavailable while its pod moves to a new node",
			Plan:      true,
		})
	}
	for _, d := range deps.Items {
		single("Deployment", d.Name, d.Namespace, d.Spec.Replicas, d.Spec.Template.Labels)
	}
	for _, s := range sts.Items {
		single("StatefulSet", s.Name, s.Namespace, s.Spec.Replicas, s.Spec.Template.Labels)
	}
	return findings, nil
}

// drainable reports whether a node drain evicts the pod: running or pending,
// not a DaemonSet or mirror (static) pod.
func drainable(p corev1.Pod) bool {
	if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
		return false
	}
	if _, ok := p.Annotations[corev1.MirrorPodAnnotationKey]; ok {
		return false
	}
	for _, o := range p.OwnerReferences {
		if o.Kind == "DaemonSet" {
			return false
		}
	}
	return true
}
