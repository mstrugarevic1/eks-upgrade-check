package checks

import (
	"context"
	"errors"
	"fmt"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/catalog"
	"github.com/mstrugarevic1/eks-upgrade-check/pkg/aws"
)

// amiParameters are the public SSM parameters with the recommended release per AMI type.
// %s is the Kubernetes minor version.
var amiParameters = map[ekstypes.AMITypes]string{
	ekstypes.AMITypesAl2023X8664Standard: "/aws/service/eks/optimized-ami/%s/amazon-linux-2023/x86_64/standard/recommended/release_version",
	ekstypes.AMITypesAl2023Arm64Standard: "/aws/service/eks/optimized-ami/%s/amazon-linux-2023/arm64/standard/recommended/release_version",
	ekstypes.AMITypesAl2X8664:            "/aws/service/eks/optimized-ami/%s/amazon-linux-2/recommended/release_version",
	ekstypes.AMITypesAl2Arm64:            "/aws/service/eks/optimized-ami/%s/amazon-linux-2-arm64/recommended/release_version",
	ekstypes.AMITypesBottlerocketX8664:   "/aws/service/bottlerocket/aws-k8s-%s/x86_64/latest/image_version",
	ekstypes.AMITypesBottlerocketArm64:   "/aws/service/bottlerocket/aws-k8s-%s/arm64/latest/image_version",
}

// AMIsCheck recommends the AMI release for managed node groups on the target version.
type AMIsCheck struct{ meta }

func (AMIsCheck) Run(ctx context.Context, sc *ScanContext) (*CheckResult, error) {
	if r, err := eksOnly(sc); r != nil || err != nil {
		return r, err
	}
	a := sc.AWSClient
	target := catalog.MinorKey(sc.TargetVersion)

	var findings []Finding
	p := eks.NewListNodegroupsPaginator(a.EKS, &eks.ListNodegroupsInput{ClusterName: &a.ClusterName})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list nodegroups: %w", err)
		}
		for _, name := range page.Nodegroups {
			out, err := a.EKS.DescribeNodegroup(ctx, &eks.DescribeNodegroupInput{ClusterName: &a.ClusterName, NodegroupName: &name})
			if err != nil {
				return nil, fmt.Errorf("describe nodegroup %s: %w", name, err)
			}
			f, err := amiPlan(ctx, a.SSM, out.Nodegroup, target)
			if err != nil {
				return nil, err
			}
			f.Resource = "Node group " + name
			findings = append(findings, f)
		}
	}

	nodes, err := sc.KubeClient.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	self := 0
	for _, n := range nodes.Items {
		if !managedNode(n) {
			self++
		}
	}
	if self > 0 {
		findings = append(findings, Finding{
			Severity:    SeverityInfo,
			Resource:    "Self-managed nodes",
			Message:     fmt.Sprintf("%d not in a managed node group, Karpenter or Fargate", self),
			Remediation: "Replace the AMI in their launch template manually.",
			Plan:        true,
		})
	}
	return newResult(findings), nil
}

func amiPlan(ctx context.Context, api aws.SSMAPI, ng *ekstypes.Nodegroup, target string) (Finding, error) {
	amiType, current := string(ng.AmiType), awssdk.ToString(ng.ReleaseVersion)
	format, ok := amiParameters[ng.AmiType]
	switch {
	case ng.AmiType == ekstypes.AMITypesCustom:
		return Finding{Severity: SeverityInfo, Message: "custom AMI", Remediation: "Update the launch template AMI manually.", Plan: true}, nil
	case !ok:
		return Finding{Severity: SeverityInfo, Message: amiType + ": no recommendation available", Remediation: "Check the AMI release for Kubernetes " + target + " manually.", Plan: true}, nil
	}
	name := fmt.Sprintf(format, target)
	out, err := api.GetParameter(ctx, &ssm.GetParameterInput{Name: &name})
	var notFound *ssmtypes.ParameterNotFound
	if errors.As(err, &notFound) {
		return Finding{
			Severity:    SeverityLow,
			Message:     fmt.Sprintf("no %s release published for Kubernetes %s", amiType, target),
			Remediation: "Move the node group to an AMI type that supports the target version.",
		}, nil
	}
	if err != nil {
		return Finding{}, fmt.Errorf("get parameter %s: %w", name, err)
	}
	return Finding{Severity: SeverityInfo, Message: fmt.Sprintf("%s %s → %s", amiType, current, awssdk.ToString(out.Parameter.Value)), Plan: true}, nil
}
