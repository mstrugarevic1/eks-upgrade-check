// Package aws wraps the AWS clients used by the EKS checks.
// Only Describe, List and Get operations are used.
package aws

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

// EKSAPI is the subset of the EKS API used by the checks.
type EKSAPI interface {
	DescribeClusterVersions(context.Context, *eks.DescribeClusterVersionsInput, ...func(*eks.Options)) (*eks.DescribeClusterVersionsOutput, error)
	DescribeCluster(context.Context, *eks.DescribeClusterInput, ...func(*eks.Options)) (*eks.DescribeClusterOutput, error)
	ListInsights(context.Context, *eks.ListInsightsInput, ...func(*eks.Options)) (*eks.ListInsightsOutput, error)
	DescribeInsight(context.Context, *eks.DescribeInsightInput, ...func(*eks.Options)) (*eks.DescribeInsightOutput, error)
	ListAddons(context.Context, *eks.ListAddonsInput, ...func(*eks.Options)) (*eks.ListAddonsOutput, error)
	DescribeAddon(context.Context, *eks.DescribeAddonInput, ...func(*eks.Options)) (*eks.DescribeAddonOutput, error)
	DescribeAddonVersions(context.Context, *eks.DescribeAddonVersionsInput, ...func(*eks.Options)) (*eks.DescribeAddonVersionsOutput, error)
	ListNodegroups(context.Context, *eks.ListNodegroupsInput, ...func(*eks.Options)) (*eks.ListNodegroupsOutput, error)
	DescribeNodegroup(context.Context, *eks.DescribeNodegroupInput, ...func(*eks.Options)) (*eks.DescribeNodegroupOutput, error)
	ListFargateProfiles(context.Context, *eks.ListFargateProfilesInput, ...func(*eks.Options)) (*eks.ListFargateProfilesOutput, error)
	DescribeFargateProfile(context.Context, *eks.DescribeFargateProfileInput, ...func(*eks.Options)) (*eks.DescribeFargateProfileOutput, error)
}

// EC2API is the subset of the EC2 API used by the checks.
type EC2API interface {
	DescribeSubnets(context.Context, *ec2.DescribeSubnetsInput, ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error)
	DescribeNetworkInterfaces(context.Context, *ec2.DescribeNetworkInterfacesInput, ...func(*ec2.Options)) (*ec2.DescribeNetworkInterfacesOutput, error)
}

// QuotasAPI is the subset of the Service Quotas API used by the checks.
type QuotasAPI interface {
	GetServiceQuota(context.Context, *servicequotas.GetServiceQuotaInput, ...func(*servicequotas.Options)) (*servicequotas.GetServiceQuotaOutput, error)
}

// SSMAPI is the subset of the SSM API used by the checks (public parameters only).
type SSMAPI interface {
	GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
}

// Client holds read-only AWS access for one EKS cluster.
type Client struct {
	EKS         EKSAPI
	EC2         EC2API
	Quotas      QuotasAPI
	SSM         SSMAPI
	ClusterName string
	Region      string
}

// New builds a client using the default AWS credential chain.
func New(ctx context.Context, clusterName, region string) (*Client, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	if err != nil {
		return nil, fmt.Errorf("load AWS config: %w", err)
	}
	return &Client{
		EKS:         eks.NewFromConfig(cfg),
		EC2:         ec2.NewFromConfig(cfg),
		Quotas:      servicequotas.NewFromConfig(cfg),
		SSM:         ssm.NewFromConfig(cfg),
		ClusterName: clusterName,
		Region:      region,
	}, nil
}

// ParseClusterName extracts the EKS cluster name and region from a kubeconfig
// cluster entry. It understands aws-cli ARNs and eksctl names.
func ParseClusterName(s string) (name, region string, ok bool) {
	// arn:aws:eks:eu-west-1:123456789012:cluster/prod
	if strings.HasPrefix(s, "arn:") {
		parts := strings.SplitN(s, ":", 6)
		if len(parts) == 6 && parts[2] == "eks" && strings.HasPrefix(parts[5], "cluster/") {
			return strings.TrimPrefix(parts[5], "cluster/"), parts[3], true
		}
		return "", "", false
	}
	// prod.eu-west-1.eksctl.io
	if rest, found := strings.CutSuffix(s, ".eksctl.io"); found {
		if i := strings.LastIndex(rest, "."); i > 0 {
			return rest[:i], rest[i+1:], true
		}
	}
	return "", "", false
}
