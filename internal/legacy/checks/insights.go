package checks

import (
	"context"
	"fmt"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/catalog"
)

// InsightsCheck reports non-passing EKS upgrade insights for the target version.
type InsightsCheck struct{ meta }

func (InsightsCheck) Run(ctx context.Context, sc *ScanContext) (*CheckResult, error) {
	if r, err := eksOnly(sc); r != nil || err != nil {
		return r, err
	}
	api, cluster := sc.AWSClient.EKS, sc.AWSClient.ClusterName
	p := eks.NewListInsightsPaginator(api, &eks.ListInsightsInput{
		ClusterName: &cluster,
		Filter: &ekstypes.InsightsFilter{
			Categories:         []ekstypes.Category{ekstypes.CategoryUpgradeReadiness},
			KubernetesVersions: []string{catalog.MinorKey(sc.TargetVersion)},
		},
	})

	var findings []Finding
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list insights: %w", err)
		}
		for _, s := range page.Insights {
			if s.InsightStatus == nil || s.InsightStatus.Status == ekstypes.InsightStatusValuePassing {
				continue
			}
			f := Finding{
				Severity: SeverityInfo,
				Resource: "Insight: " + awssdk.ToString(s.Name),
				Message:  awssdk.ToString(s.InsightStatus.Reason),
			}
			switch s.InsightStatus.Status {
			case ekstypes.InsightStatusValueError:
				f.Severity = SeverityBlock
			case ekstypes.InsightStatusValueWarning:
				f.Severity = SeverityHigh
			}
			out, err := api.DescribeInsight(ctx, &eks.DescribeInsightInput{ClusterName: &cluster, Id: s.Id})
			if err != nil {
				return nil, fmt.Errorf("describe insight %s: %w", awssdk.ToString(s.Id), err)
			}
			if out.Insight != nil {
				f.Remediation = awssdk.ToString(out.Insight.Recommendation)
			}
			findings = append(findings, f)
		}
	}
	return newResult(findings), nil
}
