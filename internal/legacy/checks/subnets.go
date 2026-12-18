package checks

import (
	"context"
	"fmt"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
)

const (
	// EKS needs up to 5 free IPs in the cluster subnets for a control plane upgrade.
	minClusterSubnetIPs = 5
	// ponytail: fixed threshold for node subnets; size it from node group surge and pods per node if needed.
	minNodeSubnetIPs = 32
	// "Network interfaces per Region" in the vpc service.
	eniQuotaService = "vpc"
	eniQuotaCode    = "L-DF5E4CA3"
)

// SubnetsCheck checks free IPs in cluster and node group subnets and the regional ENI quota.
type SubnetsCheck struct{ meta }

func (SubnetsCheck) Run(ctx context.Context, sc *ScanContext) (*CheckResult, error) {
	if r, err := eksOnly(sc); r != nil || err != nil {
		return r, err
	}
	a := sc.AWSClient
	cl, err := a.EKS.DescribeCluster(ctx, &eks.DescribeClusterInput{Name: &a.ClusterName})
	if err != nil {
		return nil, fmt.Errorf("describe cluster: %w", err)
	}
	var clusterSubnets []string
	if cl.Cluster != nil && cl.Cluster.ResourcesVpcConfig != nil {
		clusterSubnets = cl.Cluster.ResourcesVpcConfig.SubnetIds
	}

	nodeSubnets := map[string]bool{}
	p := eks.NewListNodegroupsPaginator(a.EKS, &eks.ListNodegroupsInput{ClusterName: &a.ClusterName})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list nodegroups: %w", err)
		}
		for _, ng := range page.Nodegroups {
			out, err := a.EKS.DescribeNodegroup(ctx, &eks.DescribeNodegroupInput{ClusterName: &a.ClusterName, NodegroupName: &ng})
			if err != nil {
				return nil, fmt.Errorf("describe nodegroup %s: %w", ng, err)
			}
			for _, s := range out.Nodegroup.Subnets {
				nodeSubnets[s] = true
			}
		}
	}

	ids := append([]string{}, clusterSubnets...)
	for s := range nodeSubnets {
		ids = append(ids, s)
	}
	free := map[string]int32{}
	if len(ids) > 0 {
		out, err := a.EC2.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{SubnetIds: dedupe(ids)})
		if err != nil {
			return nil, fmt.Errorf("describe subnets: %w", err)
		}
		for _, s := range out.Subnets {
			free[awssdk.ToString(s.SubnetId)] = awssdk.ToInt32(s.AvailableIpAddressCount)
		}
	}

	var findings []Finding
	low := 0
	for _, id := range clusterSubnets {
		if free[id] < minClusterSubnetIPs {
			low++
			findings = append(findings, Finding{
				Severity:    SeverityMedium,
				Resource:    "Subnet " + id,
				Message:     fmt.Sprintf("cluster subnet has %d free IPs (EKS needs up to %d)", free[id], minClusterSubnetIPs),
				Remediation: "Free IPs in the cluster subnets before the upgrade.",
			})
		}
	}
	if len(clusterSubnets) > 0 && low == len(clusterSubnets) {
		findings = append(findings, Finding{
			Severity:    SeverityBlock,
			Resource:    "cluster subnets",
			Message:     "no cluster subnet has enough free IPs for the control plane upgrade",
			Remediation: "Free IPs or update the cluster subnets (aws eks update-cluster-config).",
		})
	}
	for id := range nodeSubnets {
		if free[id] < minNodeSubnetIPs {
			findings = append(findings, Finding{
				Severity:    SeverityLow,
				Resource:    "Subnet " + id,
				Message:     fmt.Sprintf("node subnet has %d free IPs; rolling node updates start new nodes before draining old ones", free[id]),
				Remediation: "Free IPs or lower the node group maxSurge.",
			})
		}
	}
	return newResult(append(findings, eniQuota(ctx, sc)...)), nil
}

// eniQuota compares the regional ENI count to the quota. Errors become INFO findings,
// since the quota API needs extra permissions.
func eniQuota(ctx context.Context, sc *ScanContext) []Finding {
	a := sc.AWSClient
	q, err := a.Quotas.GetServiceQuota(ctx, &servicequotas.GetServiceQuotaInput{
		ServiceCode: awssdk.String(eniQuotaService),
		QuotaCode:   awssdk.String(eniQuotaCode),
	})
	if err != nil || q.Quota == nil || q.Quota.Value == nil {
		return []Finding{{Severity: SeverityInfo, Resource: "ENI quota", Message: fmt.Sprintf("could not read ENI quota: %v", err)}}
	}
	count := 0
	p := ec2.NewDescribeNetworkInterfacesPaginator(a.EC2, &ec2.DescribeNetworkInterfacesInput{MaxResults: awssdk.Int32(1000)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return []Finding{{Severity: SeverityInfo, Resource: "ENI quota", Message: "could not count ENIs: " + err.Error()}}
		}
		count += len(page.NetworkInterfaces)
	}
	limit := *q.Quota.Value
	if float64(count) >= 0.8*limit {
		return []Finding{{
			Severity:    SeverityMedium,
			Resource:    "ENI quota",
			Message:     fmt.Sprintf("%d of %.0f network interfaces in %s used", count, limit, a.Region),
			Remediation: "Request a quota increase; new nodes need ENIs during the upgrade.",
		}}
	}
	return nil
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
