package checks

import (
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

var pinningCheck = Check{
	Name:  "Pinned workloads",
	Needs: []cluster.Source{cluster.SourceDeployments, cluster.SourceStatefulSets},
	Run:   checkPinning,
}

// Workload is a Deployment or StatefulSet.
type Workload struct {
	Kind, Namespace, Name string
	Replicas              *int32
	Available             int32
	Template              corev1.PodTemplateSpec
}

// Workloads returns the Deployments and StatefulSets of the Snapshot.
func Workloads(s *cluster.Snapshot) []Workload {
	var ws []Workload
	for _, d := range s.Deployments {
		ws = append(ws, Workload{"Deployment", d.Namespace, d.Name, d.Spec.Replicas, d.Status.AvailableReplicas, d.Spec.Template})
	}
	for _, st := range s.StatefulSets {
		ws = append(ws, Workload{"StatefulSet", st.Namespace, st.Name, st.Spec.Replicas, st.Status.AvailableReplicas, st.Spec.Template})
	}
	return ws
}

// checkPinning finds workloads that cannot follow their pods to replacement nodes.
// Pins to a node group or NodePool are listed in the upgrade steps instead.
func checkPinning(s *cluster.Snapshot) Result {
	var findings []Finding
	for _, w := range Workloads(s) {
		if hosts := NodePins(w.Template.Spec)[HostnameLabel]; len(hosts) > 0 {
			findings = append(findings, Finding{
				Level:     Warn,
				Kind:      w.Kind,
				Namespace: w.Namespace,
				Name:      w.Name,
				Message:   "pinned to node " + strings.Join(hosts, ", ") + "; replacement nodes get new names, so its pods stay Pending",
				Fix:       "Remove the hostname constraint (nodeName, nodeSelector or required node affinity) before the upgrade. If the pods need certain nodes, use a label that replacement nodes also get.",
				Docs:      docsAssignPods,
			})
		}
	}
	return withFindings(findings, "no workload pinned to a hostname")
}

// NodePins returns the node label values a pod spec requires, per label key.
// spec.nodeName counts as a hostname pin.
func NodePins(spec corev1.PodSpec) map[string][]string {
	set := map[string]map[string]bool{}
	add := func(k string, vs ...string) {
		if set[k] == nil {
			set[k] = map[string]bool{}
		}
		for _, v := range vs {
			set[k][v] = true
		}
	}
	if spec.NodeName != "" {
		add(HostnameLabel, spec.NodeName)
	}
	for k, v := range spec.NodeSelector {
		add(k, v)
	}
	// Terms are ORed, so only a single required term pins the pod.
	if a := spec.Affinity; a != nil && a.NodeAffinity != nil && a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		if terms := a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms; len(terms) == 1 {
			for _, e := range terms[0].MatchExpressions {
				if e.Operator == corev1.NodeSelectorOpIn {
					add(e.Key, e.Values...)
				}
			}
		}
	}
	out := map[string][]string{}
	for k, vs := range set {
		out[k] = slices.Sorted(maps.Keys(vs))
	}
	return out
}
