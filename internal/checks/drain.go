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
				Fix:       "Run it as a Deployment, StatefulSet or Job. If it is temporary, delete it or recreate it after the upgrade.",
				Docs:      docsControllers,
			})
		}
	}
	overlapping := map[string]bool{} // "namespace/pdb"
	for _, o := range overlaps {
		for _, name := range o.pdbs {
			overlapping[o.pod.Namespace+"/"+name] = true
		}
	}
	for _, p := range s.PDBs {
		if !blocking(p) {
			continue
		}
		// Kubernetes updates the status of only one of several PDBs on the same pods, so
		// the healthy count of the others can be out of date. The overlap is reported below.
		if overlapping[p.Namespace+"/"+p.Name] && p.Status.CurrentHealthy < p.Status.ExpectedPods && !neverAllows(p) {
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
			Fix:       pdbFix(p),
			Docs:      docsPDB,
		})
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
			Fix:       "Change the PDB selectors so each pod is covered by one PDB, or delete the PDB that is not needed.",
			Docs:      docsPDB,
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

// neverAllows reports whether the PDB allows no disruptions however many pods are healthy.
func neverAllows(p policyv1.PodDisruptionBudget) bool {
	if m := p.Spec.MaxUnavailable; m != nil {
		return m.String() == "0" || m.String() == "0%"
	}
	return p.Spec.MinAvailable != nil && p.Spec.MinAvailable.String() == "100%"
}

// pdbFix explains how to let a blocking PDB allow disruptions.
func pdbFix(p policyv1.PodDisruptionBudget) string {
	minAvail, maxUnavail := "", ""
	if p.Spec.MinAvailable != nil {
		minAvail = p.Spec.MinAvailable.String()
	}
	if p.Spec.MaxUnavailable != nil {
		maxUnavail = p.Spec.MaxUnavailable.String()
	}
	fix := ""
	switch {
	case maxUnavail == "0" || maxUnavail == "0%":
		fix = "Set maxUnavailable to 1 or more. Adding replicas does not help while it is " + maxUnavail + "."
	case minAvail == "100%":
		fix = "Lower minAvailable, or use maxUnavailable: 1 instead. Adding replicas does not help while it is 100%."
	case p.Status.CurrentHealthy < p.Status.ExpectedPods:
		return "Fix the pods that are not healthy first. If the PDB still allows 0 disruptions, relax it or add replicas."
	case minAvail != "":
		fix = "Lower minAvailable, or add replicas so that more pods run than it requires."
	default:
		return "Run the scan again; if it still allows 0 disruptions, check the PDB with kubectl describe pdb."
	}
	if p.Status.ExpectedPods == 1 {
		fix += " With 1 replica, the application is unavailable while its pod moves."
	}
	return fix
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
