package checks

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

var drainCheck = Check{
	Name:  "Drain blockers",
	Needs: []cluster.Source{cluster.SourcePDBs, cluster.SourcePods, cluster.SourceDeployments, cluster.SourceStatefulSets},
	Run:   checkDrain,
}

// checkDrain finds what blocks node drains: PDBs that allow no disruptions, pods
// covered by several PDBs, and pods without a controller.
func checkDrain(s *cluster.Snapshot) Result {
	var findings []Finding
	for _, p := range s.PDBs {
		if !blocking(p) {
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
			Level:     Block,
			Kind:      "PodDisruptionBudget",
			Namespace: p.Namespace,
			Name:      p.Name,
			Message:   fmt.Sprintf("%s with %d healthy of %d expected pods allows 0 disruptions", rule, p.Status.CurrentHealthy, p.Status.ExpectedPods),
			Fix:       "Relax the PDB or add replicas before the upgrade.",
		})
	}

	sels := pdbSelectors(s.PDBs)
	for _, pod := range s.Pods {
		if !drainable(pod) {
			continue
		}
		var names []string
		for _, sel := range sels {
			if sel.matches(pod.Namespace, pod.Labels) {
				names = append(names, sel.name)
			}
		}
		if len(names) > 1 {
			findings = append(findings, Finding{
				Level:     Block,
				Kind:      "Pod",
				Namespace: pod.Namespace,
				Name:      pod.Name,
				Message:   fmt.Sprintf("covered by %d PodDisruptionBudgets (%s); the eviction API refuses to evict it", len(names), strings.Join(names, ", ")),
				Fix:       "Change the PDB selectors so each pod is covered by one PDB.",
			})
		}
		if len(pod.OwnerReferences) == 0 {
			findings = append(findings, Finding{
				Level:     Warn,
				Kind:      "Pod",
				Namespace: pod.Namespace,
				Name:      pod.Name,
				Message:   "pod has no controller; a drain deletes it and nothing recreates it",
				Fix:       "Run it as a Deployment, StatefulSet or Job, or recreate it after the upgrade.",
			})
		}
	}
	if len(s.PDBs) == 0 {
		return withFindings(findings, "no PodDisruptionBudgets")
	}
	return withFindings(findings, fmt.Sprintf("%s, all allow disruptions", Plural(len(s.PDBs), "PDB")))
}

func blocking(p policyv1.PodDisruptionBudget) bool {
	return p.Status.ExpectedPods > 0 && p.Status.DisruptionsAllowed == 0
}

// pdbSelector is a PDB with its parsed selector.
type pdbSelector struct {
	name, namespace string
	selector        labels.Selector
	blocking        bool
}

func (p pdbSelector) matches(namespace string, l map[string]string) bool {
	return p.namespace == namespace && p.selector.Matches(labels.Set(l))
}

func pdbSelectors(pdbs []policyv1.PodDisruptionBudget) []pdbSelector {
	var sels []pdbSelector
	for _, p := range pdbs {
		sel, err := metav1.LabelSelectorAsSelector(p.Spec.Selector)
		if err != nil {
			continue
		}
		sels = append(sels, pdbSelector{p.Name, p.Namespace, sel, blocking(p)})
	}
	return sels
}

// BlockedByPDB reports whether pods with these labels are covered by a PDB that
// allows no disruptions, which is already reported as a blocker.
func BlockedByPDB(s *cluster.Snapshot, namespace string, l map[string]string) bool {
	for _, sel := range pdbSelectors(s.PDBs) {
		if sel.blocking && sel.matches(namespace, l) {
			return true
		}
	}
	return false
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
