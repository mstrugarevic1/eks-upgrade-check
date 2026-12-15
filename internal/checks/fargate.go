package checks

import (
	"context"
	"fmt"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// FargateCheck checks Fargate profile health and counts pods that need a restart after the upgrade.
type FargateCheck struct{ meta }

func (FargateCheck) Run(ctx context.Context, sc *ScanContext) (*CheckResult, error) {
	if r, err := eksOnly(sc); r != nil || err != nil {
		return r, err
	}
	api, cluster := sc.AWSClient.EKS, sc.AWSClient.ClusterName

	var names []string
	p := eks.NewListFargateProfilesPaginator(api, &eks.ListFargateProfilesInput{ClusterName: &cluster})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list fargate profiles: %w", err)
		}
		names = append(names, page.FargateProfileNames...)
	}
	if len(names) == 0 {
		return skipped("no Fargate profiles found"), nil
	}

	var findings []Finding
	for _, name := range names {
		out, err := api.DescribeFargateProfile(ctx, &eks.DescribeFargateProfileInput{ClusterName: &cluster, FargateProfileName: &name})
		if err != nil {
			return nil, fmt.Errorf("describe fargate profile %s: %w", name, err)
		}
		if st := out.FargateProfile.Status; st != ekstypes.FargateProfileStatusActive {
			findings = append(findings, Finding{
				Severity:    SeverityMedium,
				Resource:    "FargateProfile/" + awssdk.ToString(out.FargateProfile.FargateProfileName),
				Message:     "profile status " + string(st),
				Remediation: "Resolve the profile status before the upgrade.",
			})
		}
	}

	pods, err := sc.KubeClient.Clientset.CoreV1().Pods("").List(ctx, metav1.ListOptions{LabelSelector: "eks.amazonaws.com/fargate-profile"})
	if err != nil {
		return nil, fmt.Errorf("list fargate pods: %w", err)
	}
	if n := len(pods.Items); n > 0 {
		findings = append(findings, Finding{
			Severity:    SeverityInfo,
			Resource:    "Fargate pods",
			Message:     fmt.Sprintf("%d pods run on Fargate and keep their kubelet version until recreated", n),
			Remediation: "Restart Fargate workloads after the control plane upgrade.",
		})
	}
	return newResult(findings), nil
}
