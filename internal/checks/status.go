package checks

import (
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

var statusCheck = Check{
	Name:  "EKS status",
	Needs: []cluster.Source{cluster.SourceEKSCluster, cluster.SourceNodeGroups},
	Run:   checkStatus,
}

// checkStatus checks that the cluster and its managed node groups are ACTIVE.
// EKS rejects a version update while the cluster is in any other status.
func checkStatus(s *cluster.Snapshot) Result {
	var findings []Finding
	if s.Cluster != nil && s.Cluster.Status != ekstypes.ClusterStatusActive {
		findings = append(findings, Finding{
			Level:   Block,
			Kind:    "EKS cluster",
			Name:    s.ClusterName,
			Message: "cluster status " + string(s.Cluster.Status),
			Fix:     "EKS rejects a version update in this status. If an update is running, wait until it finishes. Otherwise check the cluster health issues in the EKS console.",
			Docs:    docsUpdateCluster,
		})
	}
	for _, g := range s.NodeGroups {
		if g.Status != string(ekstypes.NodegroupStatusActive) {
			findings = append(findings, Finding{
				Level:   Warn,
				Kind:    "Node group",
				Name:    g.Name,
				Message: "node group status " + g.Status,
				Fix:     "If an update is running, wait until it finishes. Otherwise fix the health issues listed here, or with aws eks describe-nodegroup, before the upgrade.",
				Docs:    docsNodeGroups,
				Details: g.HealthIssues,
			})
		}
	}
	summary := "cluster ACTIVE, no managed node groups"
	if n := len(s.NodeGroups); n > 0 {
		summary = "cluster and " + Plural(n, "node group") + " ACTIVE"
	}
	return withFindings(findings, summary)
}
