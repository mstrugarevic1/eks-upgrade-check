package checks

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

var nodesCheck = Check{
	Name:  "Node health",
	Needs: []cluster.Source{cluster.SourceNodes},
	Run:   checkNodes,
}

func checkNodes(s *cluster.Snapshot) Result {
	var findings []Finding
	for _, n := range s.Nodes {
		if !nodeReady(n) {
			findings = append(findings, Finding{Level: Warn, Kind: "Node", Name: n.Name, Message: "status NotReady", Fix: "Investigate node health before the upgrade."})
		}
		if n.Spec.Unschedulable {
			findings = append(findings, Finding{Level: Warn, Kind: "Node", Name: n.Name, Message: "node is cordoned", Fix: "Uncordon or remove the node so drains have capacity."})
		}
	}
	if len(s.Nodes) == 0 {
		return ok("no nodes")
	}
	return withFindings(findings, fmt.Sprintf("%s, all Ready and schedulable", Plural(len(s.Nodes), "node")))
}

func nodeReady(n corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// Node labels that tie a node to a managed node group, Karpenter or Fargate.
const (
	HostnameLabel    = "kubernetes.io/hostname"
	NodegroupLabel   = "eks.amazonaws.com/nodegroup"
	NodepoolLabel    = "karpenter.sh/nodepool"
	ComputeTypeLabel = "eks.amazonaws.com/compute-type"
)

// SelfManaged reports whether a node is not in a managed node group, Karpenter or Fargate.
func SelfManaged(n corev1.Node) bool {
	for _, l := range []string{NodegroupLabel, NodepoolLabel, ComputeTypeLabel} {
		if _, ok := n.Labels[l]; ok {
			return false
		}
	}
	return true
}
