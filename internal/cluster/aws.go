package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/version"
)

// EKSAPI is the subset of the EKS API used by the collectors.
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

// EC2API is the subset of the EC2 API used by the collectors.
type EC2API interface {
	DescribeSubnets(context.Context, *ec2.DescribeSubnetsInput, ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error)
	DescribeNetworkInterfaces(context.Context, *ec2.DescribeNetworkInterfacesInput, ...func(*ec2.Options)) (*ec2.DescribeNetworkInterfacesOutput, error)
}

// QuotasAPI is the subset of the Service Quotas API used by the collectors.
type QuotasAPI interface {
	GetServiceQuota(context.Context, *servicequotas.GetServiceQuotaInput, ...func(*servicequotas.Options)) (*servicequotas.GetServiceQuotaOutput, error)
}

// SSMAPI is the subset of the SSM API used by the collectors (public parameters only).
type SSMAPI interface {
	GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
}

// STSAPI is the subset of the STS API used to check the credentials.
type STSAPI interface {
	GetCallerIdentity(context.Context, *sts.GetCallerIdentityInput, ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error)
}

// AWS holds read-only AWS access for one EKS cluster.
type AWS struct {
	STS         STSAPI
	EKS         EKSAPI
	EC2         EC2API
	Quotas      QuotasAPI
	SSM         SSMAPI
	ClusterName string
	Region      string
}

// NewAWS builds the clients with the default AWS credential chain.
func NewAWS(ctx context.Context, clusterName, region string) (*AWS, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	if err != nil {
		return nil, fmt.Errorf("load AWS config: %w", err)
	}
	return &AWS{
		STS:         sts.NewFromConfig(cfg),
		EKS:         eks.NewFromConfig(cfg),
		EC2:         ec2.NewFromConfig(cfg),
		Quotas:      servicequotas.NewFromConfig(cfg),
		SSM:         ssm.NewFromConfig(cfg),
		ClusterName: clusterName,
		Region:      region,
	}, nil
}

// ParseClusterName extracts the EKS cluster name, region and account ID from a
// kubeconfig cluster entry. It understands aws-cli ARNs and eksctl names; eksctl
// names have no account ID.
func ParseClusterName(s string) (name, region, account string, ok bool) {
	// arn:aws:eks:eu-west-1:123456789012:cluster/prod
	if strings.HasPrefix(s, "arn:") {
		parts := strings.SplitN(s, ":", 6)
		if len(parts) == 6 && parts[2] == "eks" && strings.HasPrefix(parts[5], "cluster/") {
			return strings.TrimPrefix(parts[5], "cluster/"), parts[3], parts[4], true
		}
		return "", "", "", false
	}
	// prod.eu-west-1.eksctl.io
	if rest, found := strings.CutSuffix(s, ".eksctl.io"); found {
		if i := strings.LastIndex(rest, "."); i > 0 {
			return rest[:i], rest[i+1:], "", true
		}
	}
	return "", "", "", false
}

func (c *collector) eksVersions() {
	a, s := c.aws, c.s
	s.Versions = map[string]ekstypes.ClusterVersionInformation{}
	var latest *version.Version
	p := eks.NewDescribeClusterVersionsPaginator(a.EKS, &eks.DescribeClusterVersionsInput{ClusterType: awssdk.String("eks"), IncludeAll: awssdk.Bool(true)})
	for p.HasMorePages() {
		ok := c.call(SourceEKSVersions, "eks:DescribeClusterVersions", func() (int, error) {
			page, err := p.NextPage(c.ctx)
			if err != nil {
				return 0, err
			}
			for _, info := range page.ClusterVersions {
				key := awssdk.ToString(info.ClusterVersion)
				v, err := version.ParseMajorMinor(key)
				if err != nil {
					continue
				}
				s.Versions[key] = info
				if latest == nil || v.GreaterThan(latest) {
					latest = v
				}
			}
			return len(page.ClusterVersions), nil
		})
		if !ok {
			return
		}
	}
	if latest == nil {
		c.fail(SourceEKSVersions, errors.New("EKS returned no cluster versions"))
		return
	}
	s.Latest = minorKey(latest)
}

func (c *collector) eksCluster() {
	c.call(SourceEKSCluster, "eks:DescribeCluster", func() (int, error) {
		out, err := c.aws.EKS.DescribeCluster(c.ctx, &eks.DescribeClusterInput{Name: &c.aws.ClusterName})
		if err != nil {
			return 0, err
		}
		c.s.Cluster = out.Cluster
		return 1, nil
	})
}

func (c *collector) insights() {
	a := c.aws
	p := eks.NewListInsightsPaginator(a.EKS, &eks.ListInsightsInput{
		ClusterName: &a.ClusterName,
		Filter: &ekstypes.InsightsFilter{
			Categories:         []ekstypes.Category{ekstypes.CategoryUpgradeReadiness},
			KubernetesVersions: []string{c.s.Target},
		},
	})
	var summaries []ekstypes.InsightSummary
	for p.HasMorePages() {
		ok := c.call(SourceInsights, "eks:ListInsights", func() (int, error) {
			page, err := p.NextPage(c.ctx)
			if err != nil {
				return 0, err
			}
			summaries = append(summaries, page.Insights...)
			return len(page.Insights), nil
		})
		if !ok {
			return
		}
	}
	for _, sum := range summaries {
		in := Insight{
			ID:          awssdk.ToString(sum.Id),
			Name:        awssdk.ToString(sum.Name),
			LastRefresh: awssdk.ToTime(sum.LastRefreshTime),
		}
		if sum.InsightStatus != nil {
			in.Status = string(sum.InsightStatus.Status)
			in.Reason = awssdk.ToString(sum.InsightStatus.Reason)
		}
		if in.Status != string(ekstypes.InsightStatusValuePassing) {
			ok := c.call(SourceInsights, "eks:DescribeInsight", func() (int, error) {
				out, err := a.EKS.DescribeInsight(c.ctx, &eks.DescribeInsightInput{ClusterName: &a.ClusterName, Id: sum.Id})
				if err != nil {
					return 0, err
				}
				addInsightDetails(&in, out.Insight)
				return 1, nil
			})
			if !ok {
				return
			}
		}
		c.s.Insights = append(c.s.Insights, in)
	}
}

func addInsightDetails(in *Insight, d *ekstypes.Insight) {
	if d == nil {
		return
	}
	in.Recommendation = awssdk.ToString(d.Recommendation)
	for _, r := range d.Resources {
		if r.InsightStatus != nil && r.InsightStatus.Status == ekstypes.InsightStatusValuePassing {
			continue
		}
		uri := awssdk.ToString(r.KubernetesResourceUri)
		if uri == "" {
			uri = awssdk.ToString(r.Arn)
		}
		in.Resources = append(in.Resources, uri)
	}
	if d.CategorySpecificSummary == nil {
		return
	}
	for _, dep := range d.CategorySpecificSummary.DeprecationDetails {
		x := Deprecation{Usage: awssdk.ToString(dep.Usage), ReplacedWith: awssdk.ToString(dep.ReplacedWith)}
		for _, cs := range dep.ClientStats {
			x.Clients = append(x.Clients, Client{UserAgent: awssdk.ToString(cs.UserAgent), Requests: cs.NumberOfRequestsLast30Days})
		}
		in.Deprecations = append(in.Deprecations, x)
	}
}

// coreAddons maps EKS add-on names to the kube-system workloads that run them.
var coreAddons = []struct{ addon, kind, name string }{
	{"coredns", "Deployment", "coredns"},
	{"kube-proxy", "DaemonSet", "kube-proxy"},
	{"vpc-cni", "DaemonSet", "aws-node"},
}

func (c *collector) addons() {
	a := c.aws
	var names []string
	p := eks.NewListAddonsPaginator(a.EKS, &eks.ListAddonsInput{ClusterName: &a.ClusterName})
	for p.HasMorePages() {
		ok := c.call(SourceAddons, "eks:ListAddons", func() (int, error) {
			page, err := p.NextPage(c.ctx)
			if err != nil {
				return 0, err
			}
			names = append(names, page.Addons...)
			return len(page.Addons), nil
		})
		if !ok {
			return
		}
	}
	for _, name := range names {
		var ad Addon
		ok := c.call(SourceAddons, "eks:DescribeAddon", func() (int, error) {
			out, err := a.EKS.DescribeAddon(c.ctx, &eks.DescribeAddonInput{ClusterName: &a.ClusterName, AddonName: &name})
			if err != nil {
				return 0, err
			}
			ad = Addon{
				Name:       name,
				Version:    awssdk.ToString(out.Addon.AddonVersion),
				Status:     string(out.Addon.Status),
				Configured: awssdk.ToString(out.Addon.ConfigurationValues) != "",
			}
			return 1, nil
		})
		if !ok {
			return
		}
		compatible, def, ok := c.addonVersions(name)
		if !ok {
			return
		}
		ad.Default, ad.Latest = def, newestVersion(compatible)
		c.s.Addons = append(c.s.Addons, ad)
	}

	for _, core := range coreAddons {
		if slices.Contains(names, core.addon) {
			continue
		}
		var containers []corev1.Container
		found := true
		ok := c.call(SourceAddons, "get "+strings.ToLower(core.kind)+" kube-system/"+core.name, func() (int, error) {
			var err error
			if core.kind == "Deployment" {
				var d *appsv1.Deployment
				if d, err = c.kube.Clientset.AppsV1().Deployments("kube-system").Get(c.ctx, core.name, metav1.GetOptions{}); err == nil {
					containers = d.Spec.Template.Spec.Containers
				}
			} else {
				var ds *appsv1.DaemonSet
				if ds, err = c.kube.Clientset.AppsV1().DaemonSets("kube-system").Get(c.ctx, core.name, metav1.GetOptions{}); err == nil {
					containers = ds.Spec.Template.Spec.Containers
				}
			}
			if apierrors.IsNotFound(err) {
				found = false
				return 0, nil
			}
			return 1, err
		})
		if !ok {
			return
		}
		if !found {
			continue
		}
		tag := ""
		for i, ctr := range containers {
			if i == 0 || ctr.Name == core.name {
				tag = ImageTag(ctr.Image)
			}
		}
		compatible, def, ok := c.addonVersions(core.addon)
		if !ok {
			return
		}
		c.s.SelfManagedAddons = append(c.s.SelfManagedAddons, SelfManagedAddon{
			Name:       core.addon,
			Workload:   core.kind + " kube-system/" + core.name,
			Tag:        tag,
			Compatible: compatible,
			Default:    def,
		})
	}
}

// addonVersions lists the add-on versions compatible with the target and the default one.
func (c *collector) addonVersions(name string) (versions []string, def string, ok bool) {
	target := c.s.Target
	p := eks.NewDescribeAddonVersionsPaginator(c.aws.EKS, &eks.DescribeAddonVersionsInput{AddonName: &name, KubernetesVersion: &target})
	for p.HasMorePages() {
		ok := c.call(SourceAddons, "eks:DescribeAddonVersions", func() (int, error) {
			page, err := p.NextPage(c.ctx)
			if err != nil {
				return 0, err
			}
			n := 0
			for _, info := range page.Addons {
				for _, v := range info.AddonVersions {
					n++
					versions = append(versions, awssdk.ToString(v.AddonVersion))
					for _, cv := range v.Compatibilities {
						if cv.DefaultVersion && awssdk.ToString(cv.ClusterVersion) == target {
							def = awssdk.ToString(v.AddonVersion)
						}
					}
				}
			}
			return n, nil
		})
		if !ok {
			return nil, "", false
		}
	}
	return versions, def, true
}

// newestVersion returns the highest semantic version, such as v1.19.2-eksbuild.1.
func newestVersion(vs []string) string {
	var best *version.Version
	newest := ""
	for _, s := range vs {
		v, err := version.ParseSemantic(s)
		if err != nil {
			continue
		}
		if best == nil || v.GreaterThan(best) {
			best, newest = v, s
		}
	}
	return newest
}

func (c *collector) nodeGroups() {
	a := c.aws
	var names []string
	p := eks.NewListNodegroupsPaginator(a.EKS, &eks.ListNodegroupsInput{ClusterName: &a.ClusterName})
	for p.HasMorePages() {
		ok := c.call(SourceNodeGroups, "eks:ListNodegroups", func() (int, error) {
			page, err := p.NextPage(c.ctx)
			if err != nil {
				return 0, err
			}
			names = append(names, page.Nodegroups...)
			return len(page.Nodegroups), nil
		})
		if !ok {
			return
		}
	}
	for _, name := range names {
		ok := c.call(SourceNodeGroups, "eks:DescribeNodegroup", func() (int, error) {
			out, err := a.EKS.DescribeNodegroup(c.ctx, &eks.DescribeNodegroupInput{ClusterName: &a.ClusterName, NodegroupName: &name})
			if err != nil {
				return 0, err
			}
			ng := out.Nodegroup
			g := NodeGroup{
				Name:           name,
				AMIType:        string(ng.AmiType),
				ReleaseVersion: awssdk.ToString(ng.ReleaseVersion),
				Status:         string(ng.Status),
				Subnets:        ng.Subnets,
			}
			if ng.Health != nil {
				for _, is := range ng.Health.Issues {
					g.HealthIssues = append(g.HealthIssues, string(is.Code)+": "+awssdk.ToString(is.Message))
				}
			}
			if ng.ScalingConfig != nil {
				g.DesiredSize = awssdk.ToInt32(ng.ScalingConfig.DesiredSize)
			}
			if u := ng.UpdateConfig; u != nil {
				g.MaxUnavailable = awssdk.ToInt32(u.MaxUnavailable)
				g.MaxUnavailablePercentage = awssdk.ToInt32(u.MaxUnavailablePercentage)
			}
			c.s.NodeGroups = append(c.s.NodeGroups, g)
			return 1, nil
		})
		if !ok {
			return
		}
	}
}

// AMIParameters are the public SSM parameters with the recommended release per AMI type.
// %s is the Kubernetes minor version.
var AMIParameters = map[string]string{
	string(ekstypes.AMITypesAl2023X8664Standard): "/aws/service/eks/optimized-ami/%s/amazon-linux-2023/x86_64/standard/recommended/release_version",
	string(ekstypes.AMITypesAl2023Arm64Standard): "/aws/service/eks/optimized-ami/%s/amazon-linux-2023/arm64/standard/recommended/release_version",
	string(ekstypes.AMITypesAl2X8664):            "/aws/service/eks/optimized-ami/%s/amazon-linux-2/recommended/release_version",
	string(ekstypes.AMITypesAl2Arm64):            "/aws/service/eks/optimized-ami/%s/amazon-linux-2-arm64/recommended/release_version",
	string(ekstypes.AMITypesBottlerocketX8664):   "/aws/service/bottlerocket/aws-k8s-%s/x86_64/latest/image_version",
	string(ekstypes.AMITypesBottlerocketArm64):   "/aws/service/bottlerocket/aws-k8s-%s/arm64/latest/image_version",
}

// amis reads the recommended AMI release for the target for every node group
// with a known AMI type.
func (c *collector) amis() {
	for i := range c.s.NodeGroups {
		g := &c.s.NodeGroups[i]
		format, known := AMIParameters[g.AMIType]
		if !known {
			continue
		}
		name := fmt.Sprintf(format, c.s.Target)
		ok := c.call(SourceAMIs, "ssm:GetParameter", func() (int, error) {
			out, err := c.aws.SSM.GetParameter(c.ctx, &ssm.GetParameterInput{Name: &name})
			var notFound *ssmtypes.ParameterNotFound
			if errors.As(err, &notFound) {
				g.TargetReleaseMissing = true
				return 0, nil
			}
			if err != nil {
				return 0, err
			}
			g.TargetRelease = awssdk.ToString(out.Parameter.Value)
			return 1, nil
		})
		if !ok {
			return
		}
	}
}

func (c *collector) fargate() {
	a := c.aws
	var names []string
	p := eks.NewListFargateProfilesPaginator(a.EKS, &eks.ListFargateProfilesInput{ClusterName: &a.ClusterName})
	for p.HasMorePages() {
		ok := c.call(SourceFargate, "eks:ListFargateProfiles", func() (int, error) {
			page, err := p.NextPage(c.ctx)
			if err != nil {
				return 0, err
			}
			names = append(names, page.FargateProfileNames...)
			return len(page.FargateProfileNames), nil
		})
		if !ok {
			return
		}
	}
	for _, name := range names {
		ok := c.call(SourceFargate, "eks:DescribeFargateProfile", func() (int, error) {
			out, err := a.EKS.DescribeFargateProfile(c.ctx, &eks.DescribeFargateProfileInput{ClusterName: &a.ClusterName, FargateProfileName: &name})
			if err != nil {
				return 0, err
			}
			c.s.FargateProfiles = append(c.s.FargateProfiles, *out.FargateProfile)
			return 1, nil
		})
		if !ok {
			return
		}
	}
}

// subnets reads the cluster and node group subnets.
func (c *collector) subnets() {
	var ids []string
	if c.s.Cluster != nil && c.s.Cluster.ResourcesVpcConfig != nil {
		ids = append(ids, c.s.Cluster.ResourcesVpcConfig.SubnetIds...)
	}
	for _, g := range c.s.NodeGroups {
		ids = append(ids, g.Subnets...)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	c.s.Subnets = map[string]Subnet{}
	if len(ids) == 0 {
		return
	}
	c.call(SourceSubnets, "ec2:DescribeSubnets", func() (int, error) {
		out, err := c.aws.EC2.DescribeSubnets(c.ctx, &ec2.DescribeSubnetsInput{SubnetIds: ids})
		if err != nil {
			return 0, err
		}
		for _, sn := range out.Subnets {
			c.s.Subnets[awssdk.ToString(sn.SubnetId)] = Subnet{AZ: awssdk.ToString(sn.AvailabilityZone), Free: awssdk.ToInt32(sn.AvailableIpAddressCount)}
		}
		return len(out.Subnets), nil
	})
}

// "Network interfaces per Region" in the vpc service.
const (
	eniQuotaService = "vpc"
	eniQuotaCode    = "L-DF5E4CA3"
)

func (c *collector) eniQuota() {
	a := c.aws
	ok := c.call(SourceENIQuota, "servicequotas:GetServiceQuota", func() (int, error) {
		q, err := a.Quotas.GetServiceQuota(c.ctx, &servicequotas.GetServiceQuotaInput{
			ServiceCode: awssdk.String(eniQuotaService),
			QuotaCode:   awssdk.String(eniQuotaCode),
		})
		if err != nil {
			return 0, err
		}
		if q.Quota == nil || q.Quota.Value == nil {
			return 0, errors.New("no quota value returned")
		}
		c.s.ENIQuota = *q.Quota.Value
		return 1, nil
	})
	if !ok {
		return
	}
	p := ec2.NewDescribeNetworkInterfacesPaginator(a.EC2, &ec2.DescribeNetworkInterfacesInput{MaxResults: awssdk.Int32(1000)})
	for p.HasMorePages() {
		ok := c.call(SourceENIQuota, "ec2:DescribeNetworkInterfaces", func() (int, error) {
			page, err := p.NextPage(c.ctx)
			if err != nil {
				return 0, err
			}
			c.s.ENIs += len(page.NetworkInterfaces)
			return len(page.NetworkInterfaces), nil
		})
		if !ok {
			return
		}
	}
}
