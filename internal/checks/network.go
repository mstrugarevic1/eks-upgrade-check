package checks

import (
	"fmt"
	"slices"
	"strings"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

// EKS needs up to 5 free IPs in the cluster subnets for a control plane upgrade.
const minClusterSubnetIPs = 5

var subnetsCheck = Check{
	Name:  "Subnets",
	Needs: []cluster.Source{cluster.SourceEKSCluster, cluster.SourceNodeGroups, cluster.SourceSubnets, cluster.SourceNodes},
	Run:   checkSubnets,
}

func checkSubnets(s *cluster.Snapshot) Result {
	var findings []Finding
	var clusterSubnets []string
	if s.Cluster != nil && s.Cluster.ResourcesVpcConfig != nil {
		clusterSubnets = s.Cluster.ResourcesVpcConfig.SubnetIds
	}
	var low []string
	for _, id := range clusterSubnets {
		if s.Subnets[id].Free < minClusterSubnetIPs {
			low = append(low, id)
		}
	}
	if len(low) > 0 && len(low) == len(clusterSubnets) {
		findings = append(findings, Finding{
			Level:   Block,
			Kind:    "Cluster subnets",
			Message: fmt.Sprintf("no cluster subnet has %d free IPs for the control plane upgrade", minClusterSubnetIPs),
			Fix:     "EKS creates new network interfaces in these subnets during the upgrade, and the update fails without free IPs. Delete unused network interfaces, or switch to other subnets with aws eks update-cluster-config.",
			Docs:    docsSubnets,
		})
	} else {
		for _, id := range low {
			findings = append(findings, Finding{
				Level:   Warn,
				Kind:    "Subnet",
				Name:    id,
				Message: fmt.Sprintf("cluster subnet has %d free IPs (EKS needs up to %d)", s.Subnets[id].Free, minClusterSubnetIPs),
				Fix:     "EKS may place its new network interfaces in any cluster subnet. Delete unused network interfaces in this subnet, or replace it with aws eks update-cluster-config.",
				Docs:    docsSubnets,
			})
		}
	}

	var parts []string
	for _, g := range s.NodeGroups {
		e, ok := estimate(s, g)
		if !ok {
			parts = append(parts, g.Name+" has no nodes, estimate skipped")
			continue
		}
		parts = append(parts, fmt.Sprintf("%s needs ~%d free IPs, has %d", g.Name, e.need, e.free))
		if e.free < e.need {
			findings = append(findings, Finding{
				Level:   Warn,
				Kind:    "Node group",
				Name:    g.Name,
				Message: fmt.Sprintf("rolling update can start up to %d nodes × %d IPs = %d; the subnets of %s have %d free", e.surge, e.ipsPerNode, e.need, g.Name, e.free),
				Fix:     "New nodes start before the old ones are removed, so both need IPs. Free IPs in these subnets. The estimate is the highest number of new nodes; with VPC CNI prefix delegation it is too high.",
				Docs:    docsNodeUpdate,
			})
		}
	}
	summary := strings.Join(parts, "; ")
	if summary == "" {
		summary = "cluster subnets have free IPs; no managed node groups"
	}
	return withFindings(findings, summary)
}

type subnetEstimate struct {
	surge, ipsPerNode, need, free int
}

// estimate sizes the IPs a managed node group rolling update needs. It follows
// https://docs.aws.amazon.com/eks/latest/userguide/managed-node-update-behavior.html and
// assumes the VPC CNI without prefix delegation: one IP per pod plus one for the node.
func estimate(s *cluster.Snapshot, g cluster.NodeGroup) (subnetEstimate, bool) {
	maxPods := int64(-1)
	for _, n := range s.Nodes {
		if n.Labels[NodegroupLabel] != g.Name {
			continue
		}
		maxPods = max(maxPods, n.Status.Allocatable.Pods().Value())
	}
	if maxPods < 0 {
		return subnetEstimate{}, false
	}

	free := 0
	for _, id := range slices.Compact(slices.Sorted(slices.Values(g.Subnets))) {
		free += int(s.Subnets[id].Free)
	}

	maxUnavailable := 1
	switch {
	case g.MaxUnavailable > 0:
		maxUnavailable = int(g.MaxUnavailable)
	case g.MaxUnavailablePercentage > 0:
		maxUnavailable = int((g.DesiredSize*g.MaxUnavailablePercentage + 99) / 100) // ceil
	}
	e := subnetEstimate{surge: max(2*AZCount(s, g), maxUnavailable), ipsPerNode: int(maxPods) + 1, free: free}
	e.need = e.surge * e.ipsPerNode
	return e, true
}

// AZCount returns the number of Availability Zones of a node group's subnets.
func AZCount(s *cluster.Snapshot, g cluster.NodeGroup) int {
	azs := map[string]bool{}
	for _, id := range g.Subnets {
		if az := s.Subnets[id].AZ; az != "" {
			azs[az] = true
		}
	}
	return len(azs)
}

// ENIs in the region at or above this share of the quota are reported.
const eniWarn = 0.8

var eniCheck = Check{
	Name:  "ENI quota",
	Needs: []cluster.Source{cluster.SourceENIQuota},
	Run:   checkENIQuota,
}

func checkENIQuota(s *cluster.Snapshot) Result {
	if float64(s.ENIs) >= eniWarn*s.ENIQuota {
		return withFindings([]Finding{{
			Level:   Warn,
			Kind:    "ENI quota",
			Message: fmt.Sprintf("%d of %.0f network interfaces in %s used", s.ENIs, s.ENIQuota, s.Region),
			Fix:     "New nodes need network interfaces during the upgrade. Delete unused ones, or request an increase of Network interfaces per Region in Service Quotas before the upgrade.",
			Docs:    docsQuota,
		}}, "")
	}
	return ok(fmt.Sprintf("%d of %.0f network interfaces used", s.ENIs, s.ENIQuota))
}
