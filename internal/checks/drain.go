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
// covered by several PDBs (one finding per set of PDBs), and pods without a
// controller. PDB problems are warnings when EKS Auto Mode manages the nodes.
func checkDrain(s *cluster.Snapshot) Result {
	var findings []Finding
	level, suffix := Block, ""
	if OnlyAutoMode(s) {
		level, suffix = Warn, "; this delays EKS Auto Mode node replacement"
	}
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
			Level:     level,
			Kind:      "PodDisruptionBudget",
			Namespace: p.Namespace,
			Name:      p.Name,
			Message:   fmt.Sprintf("%s with %d healthy of %d expected pods allows 0 disruptions", rule, p.Status.CurrentHealthy, p.Status.ExpectedPods) + suffix,
			Fix:       "Relax the PDB or add replicas before the upgrade.",
		})
	}

	type overlap struct {
		pod   corev1.Pod // first pod
		count int
		pdbs  []string
	}
	var overlaps []*overlap
	byPDBs := map[string]*overlap{} // "namespace/pdb,pdb"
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
			key := pod.Namespace + "/" + strings.Join(names, ",")
			o := byPDBs[key]
			if o == nil {
				o = &overlap{pod: pod, pdbs: names}
				byPDBs[key] = o
				overlaps = append(overlaps, o)
			}
			o.count++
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
	for _, o := range overlaps {
		covered, evict := "covered by", "evict it"
		if o.count > 1 {
			covered, evict = "this and "+Plural(o.count-1, "other pod")+" are covered by", "evict them"
		}
		findings = append(findings, Finding{
			Level:     level,
			Kind:      "Pod",
			Namespace: o.pod.Namespace,
			Name:      o.pod.Name,
			Message:   fmt.Sprintf("%s %d PodDisruptionBudgets (%s); the eviction API refuses to %s", covered, len(o.pdbs), strings.Join(o.pdbs, ", "), evict) + suffix,
			Fix:       "Change the PDB selectors so each pod is covered by one PDB.",
		})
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
// allows no disruptions, which is already reported by the drain check.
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
