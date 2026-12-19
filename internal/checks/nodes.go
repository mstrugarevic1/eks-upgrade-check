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
			findings = append(findings, Finding{Level: Warn, Kind: "Node", Name: n.Name, Message: "status NotReady", Fix: "Check the conditions and events with kubectl describe node " + n.Name + ". Fix or replace the node; its pods need capacity elsewhere during the upgrade.", Docs: docsDebugCluster})
		}
		if n.Spec.Unschedulable {
			findings = append(findings, Finding{Level: Warn, Kind: "Node", Name: n.Name, Message: "node is cordoned", Fix: "New pods are not scheduled here, so drained pods have less room. Run kubectl uncordon " + n.Name + ", or drain and remove the node.", Docs: docsDrain})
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

// AutoModeNodes counts the nodes managed by EKS Auto Mode.
func AutoModeNodes(s *cluster.Snapshot) int {
	n := 0
	for _, node := range s.Nodes {
		if node.Labels[ComputeTypeLabel] == "auto" {
			n++
		}
	}
	return n
}

// OnlyAutoMode reports whether EKS Auto Mode manages every node except Fargate
// nodes. PodDisruptionBudgets delay its node replacement but don't prevent it:
// https://docs.aws.amazon.com/eks/latest/userguide/auto-upgrade.html
func OnlyAutoMode(s *cluster.Snapshot) bool {
	for _, node := range s.Nodes {
		if t := node.Labels[ComputeTypeLabel]; t != "auto" && t != "fargate" {
			return false
		}
	}
	return AutoModeNodes(s) > 0
}

// SelfManaged reports whether a node is not in a managed node group, Karpenter or Fargate.
func SelfManaged(n corev1.Node) bool {
	for _, l := range []string{NodegroupLabel, NodepoolLabel, ComputeTypeLabel} {
		if _, ok := n.Labels[l]; ok {
			return false
		}
	}
	return true
}
