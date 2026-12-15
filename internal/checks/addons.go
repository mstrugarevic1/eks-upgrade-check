package checks

import (
	"context"
	"fmt"
	"slices"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/catalog"
)

// AddonsCheck verifies managed add-on versions are compatible with the target version.
type AddonsCheck struct{ meta }

func (AddonsCheck) Run(ctx context.Context, sc *ScanContext) (*CheckResult, error) {
	if r, err := eksOnly(sc); r != nil || err != nil {
		return r, err
	}
	api, cluster := sc.AWSClient.EKS, sc.AWSClient.ClusterName
	target := catalog.MinorKey(sc.TargetVersion)

	var names []string
	p := eks.NewListAddonsPaginator(api, &eks.ListAddonsInput{ClusterName: &cluster})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list addons: %w", err)
		}
		names = append(names, page.Addons...)
	}

	var findings []Finding
	for _, name := range names {
		out, err := api.DescribeAddon(ctx, &eks.DescribeAddonInput{ClusterName: &cluster, AddonName: &name})
		if err != nil {
			return nil, fmt.Errorf("describe addon %s: %w", name, err)
		}
		addon := out.Addon
		current := awssdk.ToString(addon.AddonVersion)
		res := "Add-on " + name + " " + current

		compatible, def, err := compatibleAddonVersions(ctx, api, name, target)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(compatible, current) {
			findings = append(findings, Finding{
				Severity:    SeverityHigh,
				Resource:    res,
				Message:     "version is not listed as compatible with Kubernetes " + target,
				Remediation: fmt.Sprintf("Update the add-on (default for %s: %s).", target, def),
			})
		}
		if addon.Status != ekstypes.AddonStatusActive {
			findings = append(findings, Finding{
				Severity:    SeverityMedium,
				Resource:    res,
				Message:     "add-on status " + string(addon.Status),
				Remediation: "Resolve add-on health issues before the upgrade.",
			})
		}
		if awssdk.ToString(addon.ConfigurationValues) != "" {
			findings = append(findings, Finding{
				Severity:    SeverityInfo,
				Resource:    res,
				Message:     "custom configuration values are set",
				Remediation: "Validate them against the new version's schema (aws eks describe-addon-configuration).",
			})
		}
	}
	return newResult(findings), nil
}

func compatibleAddonVersions(ctx context.Context, api eks.DescribeAddonVersionsAPIClient, name, k8sVersion string) (versions []string, def string, err error) {
	p := eks.NewDescribeAddonVersionsPaginator(api, &eks.DescribeAddonVersionsInput{AddonName: &name, KubernetesVersion: &k8sVersion})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, "", fmt.Errorf("describe addon versions %s: %w", name, err)
		}
		for _, info := range page.Addons {
			for _, v := range info.AddonVersions {
				versions = append(versions, awssdk.ToString(v.AddonVersion))
				for _, c := range v.Compatibilities {
					if c.DefaultVersion && awssdk.ToString(c.ClusterVersion) == k8sVersion {
						def = awssdk.ToString(v.AddonVersion)
					}
				}
			}
		}
	}
	return versions, def, nil
}
