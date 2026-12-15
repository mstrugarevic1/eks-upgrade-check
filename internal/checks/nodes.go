package checks

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/version"
)

// NodesCheck reports kubelet version skew, NotReady and cordoned nodes.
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
					Message:     fmt.Sprintf("kubelet %s (skew: %d minor versions)", n.Status.NodeInfo.KubeletVersion, skewNow),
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
	return newResult(findings), nil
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
