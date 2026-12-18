package checks

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/version"
)

// NodesCheck reports kubelet version skew, NotReady and cordoned nodes, and
// workloads pinned to a node or node group.
type NodesCheck struct{ meta }

func (NodesCheck) Run(ctx context.Context, sc *ScanContext) (*CheckResult, error) {
	nodes, err := sc.KubeClient.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}

	// Kubelets may be up to 3 minor versions older than the apiserver since 1.28, 2 before.
	maxSkew := uint(3)
	if sc.TargetVersion.Minor() < 28 {
		maxSkew = 2
	}

	var findings []Finding
	selfManaged := 0
	for _, n := range nodes.Items {
		res := "Node " + n.Name
		if kv, err := version.ParseGeneric(n.Status.NodeInfo.KubeletVersion); err == nil {
			skewAfter := int(sc.TargetVersion.Minor()) - int(kv.Minor())
			skewNow := int(sc.CurrentVersion.Minor()) - int(kv.Minor())
			switch {
			case skewAfter > int(maxSkew):
				findings = append(findings, Finding{
					Severity:    SeverityBlock,
					Resource:    res,
					Message:     fmt.Sprintf("kubelet %s would be %d minor versions behind the target (max %d)", n.Status.NodeInfo.KubeletVersion, skewAfter, maxSkew),
					Remediation: "Upgrade this node before upgrading the control plane.",
				})
			case skewNow > 0:
				findings = append(findings, Finding{
					Severity:    SeverityMedium,
					Resource:    res,
					Message:     fmt.Sprintf("kubelet %s (skew: %s)", n.Status.NodeInfo.KubeletVersion, minorVersions(skewNow)),
					Remediation: "Upgrade nodes to the current control plane version first.",
				})
			}
		}
		if !nodeReady(n) {
			findings = append(findings, Finding{
				Severity:    SeverityMedium,
				Resource:    res,
				Message:     "status NotReady",
				Remediation: "Investigate node health before the upgrade.",
			})
		}
		if n.Spec.Unschedulable {
			findings = append(findings, Finding{
				Severity:    SeverityLow,
				Resource:    res,
				Message:     "node is cordoned",
				Remediation: "Uncordon or remove the node so drains have capacity.",
			})
		}
		if !managedNode(n) {
			selfManaged++
		}
	}

	if sc.Provider == "eks" && selfManaged > 0 {
		findings = append(findings, Finding{
			Severity:    SeverityInfo,
			Resource:    "nodes",
			Message:     fmt.Sprintf("%d of %d nodes are not in a managed node group, Karpenter or Fargate", selfManaged, len(nodes.Items)),
			Remediation: "Self-managed nodes must be replaced manually after the control plane upgrade.",
		})
	}
	pinned, err := pinnedWorkloads(ctx, sc)
	if err != nil {
		return nil, err
	}
	return newResult(append(findings, pinned...)), nil
}

// Node labels that tie a workload to a node or a node group.
const (
	hostnameLabel  = "kubernetes.io/hostname"
	nodegroupLabel = "eks.amazonaws.com/nodegroup"
	nodepoolLabel  = "karpenter.sh/nodepool"
)

// pinnedWorkloads finds Deployments and StatefulSets that cannot follow their pods
// to replacement nodes (hostname) or to a new node group (node group or NodePool).
func pinnedWorkloads(ctx context.Context, sc *ScanContext) ([]Finding, error) {
	cs := sc.KubeClient.Clientset
	deps, err := cs.AppsV1().Deployments("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list deployments: %w", err)
	}
	sts, err := cs.AppsV1().StatefulSets("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list statefulsets: %w", err)
	}
	type workload struct {
		kind, name, namespace string
		spec                  corev1.PodSpec
	}
	var ws []workload
	for _, d := range deps.Items {
		ws = append(ws, workload{"Deployment", d.Name, d.Namespace, d.Spec.Template.Spec})
	}
	for _, s := range sts.Items {
		ws = append(ws, workload{"StatefulSet", s.Name, s.Namespace, s.Spec.Template.Spec})
	}

	var findings []Finding
	groups := map[string]int{} // "Node group ng1" -> workloads pinned to it
	for _, w := range ws {
		pins := nodePins(w.spec)
		if hosts := pins[hostnameLabel]; len(hosts) > 0 {
			findings = append(findings, Finding{
				Severity:    SeverityHigh,
				Resource:    w.kind + "/" + w.name,
				Namespace:   w.namespace,
				Message:     "pinned to node " + strings.Join(hosts, ", ") + "; replacement nodes get new names, so its pods stay Pending",
				Remediation: "Remove the hostname constraint (nodeName, nodeSelector or required node affinity) before the upgrade.",
			})
		}
		for label, prefix := range map[string]string{nodegroupLabel: "Node group ", nodepoolLabel: "NodePool "} {
			for _, g := range pins[label] {
				groups[prefix+g]++
			}
		}
	}
	for _, g := range slices.Sorted(maps.Keys(groups)) {
		findings = append(findings, Finding{
			Severity: SeverityInfo,
			Resource: g,
			Message:  fmt.Sprintf("%d workloads pinned with nodeSelector or required node affinity; fine for an in-place update, update them before moving to a new node group", groups[g]),
			Plan:     true,
		})
	}
	return findings, nil
}

// nodePins returns the node label values a pod spec requires, per label key.
// spec.nodeName counts as a hostname pin.
func nodePins(spec corev1.PodSpec) map[string][]string {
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
		add(hostnameLabel, spec.NodeName)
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

func nodeReady(n corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func managedNode(n corev1.Node) bool {
	for _, l := range []string{"eks.amazonaws.com/nodegroup", "karpenter.sh/nodepool", "eks.amazonaws.com/compute-type"} {
		if _, ok := n.Labels[l]; ok {
			return true
		}
	}
	return false
}
