package checks

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
	sqtypes "github.com/aws/aws-sdk-go-v2/service/servicequotas/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/mstrugarevic1/eks-upgrade-check/pkg/aws"
)

// fakeEKS returns canned responses. Methods not overridden panic via the nil embedded interface.
type fakeEKS struct {
	aws.EKSAPI
	insights      []ekstypes.InsightSummary
	addonVersion  string
	compatible    []string
	defaultAddon  string
	subnets       []string
	nodeSubnets   []string
	fargateStatus ekstypes.FargateProfileStatus
	noFargate     bool
	versions      []string
	amiType       ekstypes.AMITypes
}

func (f *fakeEKS) DescribeClusterVersions(context.Context, *eks.DescribeClusterVersionsInput, ...func(*eks.Options)) (*eks.DescribeClusterVersionsOutput, error) {
	if f.versions == nil {
		return nil, errors.New("access denied")
	}
	var out []ekstypes.ClusterVersionInformation
	for _, v := range f.versions {
		out = append(out, ekstypes.ClusterVersionInformation{ClusterVersion: awssdk.String(v)})
	}
	return &eks.DescribeClusterVersionsOutput{ClusterVersions: out}, nil
}

func (f *fakeEKS) ListInsights(context.Context, *eks.ListInsightsInput, ...func(*eks.Options)) (*eks.ListInsightsOutput, error) {
	return &eks.ListInsightsOutput{Insights: f.insights}, nil
}

func (f *fakeEKS) DescribeInsight(_ context.Context, in *eks.DescribeInsightInput, _ ...func(*eks.Options)) (*eks.DescribeInsightOutput, error) {
	return &eks.DescribeInsightOutput{Insight: &ekstypes.Insight{Id: in.Id, Recommendation: awssdk.String("do the thing")}}, nil
}

func (f *fakeEKS) ListAddons(context.Context, *eks.ListAddonsInput, ...func(*eks.Options)) (*eks.ListAddonsOutput, error) {
	return &eks.ListAddonsOutput{Addons: []string{"vpc-cni"}}, nil
}

func (f *fakeEKS) DescribeAddon(_ context.Context, in *eks.DescribeAddonInput, _ ...func(*eks.Options)) (*eks.DescribeAddonOutput, error) {
	return &eks.DescribeAddonOutput{Addon: &ekstypes.Addon{AddonName: in.AddonName, AddonVersion: &f.addonVersion, Status: ekstypes.AddonStatusActive}}, nil
}

func (f *fakeEKS) DescribeAddonVersions(context.Context, *eks.DescribeAddonVersionsInput, ...func(*eks.Options)) (*eks.DescribeAddonVersionsOutput, error) {
	var vs []ekstypes.AddonVersionInfo
	for _, v := range f.compatible {
		vs = append(vs, ekstypes.AddonVersionInfo{AddonVersion: awssdk.String(v), Compatibilities: []ekstypes.Compatibility{
			{ClusterVersion: awssdk.String("1.30"), DefaultVersion: v == f.defaultAddon},
		}})
	}
	return &eks.DescribeAddonVersionsOutput{Addons: []ekstypes.AddonInfo{{AddonVersions: vs}}}, nil
}

func (f *fakeEKS) DescribeCluster(context.Context, *eks.DescribeClusterInput, ...func(*eks.Options)) (*eks.DescribeClusterOutput, error) {
	return &eks.DescribeClusterOutput{Cluster: &ekstypes.Cluster{ResourcesVpcConfig: &ekstypes.VpcConfigResponse{SubnetIds: f.subnets}}}, nil
}

func (f *fakeEKS) ListNodegroups(context.Context, *eks.ListNodegroupsInput, ...func(*eks.Options)) (*eks.ListNodegroupsOutput, error) {
	return &eks.ListNodegroupsOutput{Nodegroups: []string{"ng1"}}, nil
}

func (f *fakeEKS) DescribeNodegroup(context.Context, *eks.DescribeNodegroupInput, ...func(*eks.Options)) (*eks.DescribeNodegroupOutput, error) {
	return &eks.DescribeNodegroupOutput{Nodegroup: &ekstypes.Nodegroup{Subnets: f.nodeSubnets, AmiType: f.amiType, ReleaseVersion: awssdk.String("1.29.10-20261101")}}, nil
}

func (f *fakeEKS) ListFargateProfiles(context.Context, *eks.ListFargateProfilesInput, ...func(*eks.Options)) (*eks.ListFargateProfilesOutput, error) {
	if f.noFargate {
		return &eks.ListFargateProfilesOutput{}, nil
	}
	return &eks.ListFargateProfilesOutput{FargateProfileNames: []string{"default"}}, nil
}

func (f *fakeEKS) DescribeFargateProfile(_ context.Context, in *eks.DescribeFargateProfileInput, _ ...func(*eks.Options)) (*eks.DescribeFargateProfileOutput, error) {
	return &eks.DescribeFargateProfileOutput{FargateProfile: &ekstypes.FargateProfile{FargateProfileName: in.FargateProfileName, Status: f.fargateStatus}}, nil
}

type fakeEC2 struct {
	aws.EC2API
	free map[string]int32
	enis int
}

func (f *fakeEC2) DescribeSubnets(context.Context, *ec2.DescribeSubnetsInput, ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error) {
	var out []ec2types.Subnet
	for id, n := range f.free {
		out = append(out, ec2types.Subnet{SubnetId: awssdk.String(id), AvailableIpAddressCount: awssdk.Int32(n)})
	}
	return &ec2.DescribeSubnetsOutput{Subnets: out}, nil
}

func (f *fakeEC2) DescribeNetworkInterfaces(context.Context, *ec2.DescribeNetworkInterfacesInput, ...func(*ec2.Options)) (*ec2.DescribeNetworkInterfacesOutput, error) {
	return &ec2.DescribeNetworkInterfacesOutput{NetworkInterfaces: make([]ec2types.NetworkInterface, f.enis)}, nil
}

type fakeQuotas struct{ limit float64 }

func (f fakeQuotas) GetServiceQuota(context.Context, *servicequotas.GetServiceQuotaInput, ...func(*servicequotas.Options)) (*servicequotas.GetServiceQuotaOutput, error) {
	return &servicequotas.GetServiceQuotaOutput{Quota: &sqtypes.ServiceQuota{Value: awssdk.Float64(f.limit)}}, nil
}

func eksSC(e *fakeEKS, c *fakeEC2) *ScanContext {
	sc := newSC()
	sc.Provider = "eks"
	sc.AWSClient = &aws.Client{EKS: e, EC2: c, Quotas: fakeQuotas{limit: 5000}, ClusterName: "prod", Region: "eu-west-1"}
	return sc
}

func TestEKSChecksSkipWithoutProvider(t *testing.T) {
	for _, c := range []CheckRunner{InsightsCheck{}, AddonsCheck{}, AMIsCheck{}, SubnetsCheck{}, FargateCheck{}} {
		wantStatus(t, run(t, c, newSC()), StatusSkip)
	}
}

func TestEKSChecksErrorWithoutClient(t *testing.T) {
	sc := newSC()
	sc.Provider = "eks"
	sc.AWSError = errors.New("no credentials")
	if _, err := (InsightsCheck{}).Run(context.Background(), sc); err == nil {
		t.Fatal("want error when AWS client is missing")
	}
}

func TestInsightsCheck(t *testing.T) {
	e := &fakeEKS{insights: []ekstypes.InsightSummary{
		{Id: awssdk.String("1"), Name: awssdk.String("ok"), InsightStatus: &ekstypes.InsightStatus{Status: ekstypes.InsightStatusValuePassing}},
		{Id: awssdk.String("2"), Name: awssdk.String("Deprecated APIs"), InsightStatus: &ekstypes.InsightStatus{Status: ekstypes.InsightStatusValueError, Reason: awssdk.String("removed API in use")}},
	}}
	r := run(t, InsightsCheck{}, eksSC(e, nil))
	wantStatus(t, r, StatusBlock)
	if len(r.Findings) != 1 || r.Findings[0].Remediation != "do the thing" {
		t.Fatalf("unexpected findings: %+v", r.Findings)
	}
}

func TestAddonsCheck(t *testing.T) {
	e := &fakeEKS{addonVersion: "v1.15.0-eksbuild.1", compatible: []string{"v1.18.0-eksbuild.1", "v1.19.1-eksbuild.2", "v1.15.0-eksbuild.1"}, defaultAddon: "v1.18.0-eksbuild.1"}
	r := run(t, AddonsCheck{}, eksSC(e, nil))
	wantStatus(t, r, StatusPass)
	want := "v1.15.0-eksbuild.1 → v1.18.0-eksbuild.1 (default for 1.30); latest compatible v1.19.1-eksbuild.2"
	if len(r.Findings) != 1 || !r.Findings[0].Plan || r.Findings[0].Message != want {
		t.Fatalf("compatible: unexpected findings: %+v", r.Findings)
	}

	e.compatible = []string{"v1.18.0-eksbuild.1"}
	r = run(t, AddonsCheck{}, eksSC(e, nil))
	wantStatus(t, r, StatusWarn)
	if len(r.Findings) != 2 || r.Findings[0].Severity != SeverityInfo || r.Findings[1].Severity != SeverityHigh {
		t.Fatalf("incompatible: unexpected findings: %+v", r.Findings)
	}
}

func TestSelfManagedAddons(t *testing.T) {
	image := func(name, tag string) corev1.PodSpec {
		return corev1.PodSpec{Containers: []corev1.Container{{Name: name, Image: "602401143452.dkr.ecr.eu-west-1.amazonaws.com/eks/" + name + ":" + tag}}}
	}
	objs := func(corednsTag string) []runtime.Object {
		return []runtime.Object{
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "coredns", Namespace: "kube-system"}, Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: image("coredns", corednsTag)}}},
			&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "kube-proxy", Namespace: "kube-system"}, Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{Spec: image("kube-proxy", "v1.18.0-minimal-eksbuild.2")}}},
			// vpc-cni is a managed add-on in fakeEKS, so this is not reported again.
			&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "aws-node", Namespace: "kube-system"}, Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{Spec: image("aws-node", "v0.1.0")}}},
		}
	}
	e := &fakeEKS{addonVersion: "v1.18.0-eksbuild.1", compatible: []string{"v1.18.0-eksbuild.1"}}

	for _, tc := range []struct {
		tag  string
		want Severity
	}{
		{"v1.10.1-eksbuild.1", SeverityMedium},
		{"latest", SeverityLow},
	} {
		sc := eksSC(e, nil)
		sc.KubeClient.Clientset = kubefake.NewClientset(objs(tc.tag)...)
		r := run(t, AddonsCheck{}, sc)
		wantStatus(t, r, StatusWarn)
		// vpc-cni recommendation plus one coredns finding; kube-proxy is compatible.
		if len(r.Findings) != 2 || r.Findings[1].Severity != tc.want || !strings.Contains(r.Findings[1].Resource, "coredns") {
			t.Fatalf("tag %s: unexpected findings: %+v", tc.tag, r.Findings)
		}
	}
}

type fakeSSM map[string]string

func (f fakeSSM) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	v, ok := f[*in.Name]
	if !ok {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Value: &v}}, nil
}

func TestAMIsCheck(t *testing.T) {
	params := fakeSSM{
		"/aws/service/eks/optimized-ami/1.30/amazon-linux-2023/x86_64/standard/recommended/release_version": "1.30.8-20261205",
		"/aws/service/bottlerocket/aws-k8s-1.30/arm64/latest/image_version":                                 "1.30.0-abc123",
	}
	for _, tc := range []struct {
		ami     ekstypes.AMITypes
		status  Status
		message string
	}{
		{ekstypes.AMITypesAl2023X8664Standard, StatusPass, "AL2023_x86_64_STANDARD 1.29.10-20261101 → 1.30.8-20261205"},
		{ekstypes.AMITypesBottlerocketArm64, StatusPass, "BOTTLEROCKET_ARM_64 1.29.10-20261101 → 1.30.0-abc123"},
		{ekstypes.AMITypesAl2X8664, StatusWarn, "no AL2_x86_64 release published for Kubernetes 1.30"},
		{ekstypes.AMITypesCustom, StatusPass, "custom AMI"},
	} {
		sc := eksSC(&fakeEKS{amiType: tc.ami}, nil)
		sc.AWSClient.SSM = params
		r := run(t, AMIsCheck{}, sc)
		wantStatus(t, r, tc.status)
		if len(r.Findings) != 1 || r.Findings[0].Message != tc.message || r.Findings[0].Resource != "Node group ng1" {
			t.Fatalf("%s: unexpected findings: %+v", tc.ami, r.Findings)
		}
	}

	sc := eksSC(&fakeEKS{amiType: ekstypes.AMITypesAl2023X8664Standard}, nil)
	sc.AWSClient.SSM = params
	sc.KubeClient.Clientset = kubefake.NewClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "self", Labels: map[string]string{}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "managed", Labels: map[string]string{"eks.amazonaws.com/nodegroup": "ng1"}}},
	)
	r := run(t, AMIsCheck{}, sc)
	if len(r.Findings) != 2 || r.Findings[1].Message != "1 not in a managed node group, Karpenter or Fargate" {
		t.Fatalf("self-managed nodes: unexpected findings: %+v", r.Findings)
	}
}

func TestSubnetsCheck(t *testing.T) {
	e := &fakeEKS{subnets: []string{"subnet-a", "subnet-b"}, nodeSubnets: []string{"subnet-c"}}
	c := &fakeEC2{free: map[string]int32{"subnet-a": 100, "subnet-b": 100, "subnet-c": 500}, enis: 10}
	wantStatus(t, run(t, SubnetsCheck{}, eksSC(e, c)), StatusPass)

	c.free = map[string]int32{"subnet-a": 2, "subnet-b": 0, "subnet-c": 500}
	wantStatus(t, run(t, SubnetsCheck{}, eksSC(e, c)), StatusBlock)

	c.free = map[string]int32{"subnet-a": 100, "subnet-b": 100, "subnet-c": 500}
	c.enis = 4500
	wantStatus(t, run(t, SubnetsCheck{}, eksSC(e, c)), StatusWarn)
}

func TestFargateCheck(t *testing.T) {
	e := &fakeEKS{noFargate: true}
	wantStatus(t, run(t, FargateCheck{}, eksSC(e, nil)), StatusSkip)

	e = &fakeEKS{fargateStatus: ekstypes.FargateProfileStatusActive}
	wantStatus(t, run(t, FargateCheck{}, eksSC(e, nil)), StatusPass)

	e.fargateStatus = ekstypes.FargateProfileStatusCreateFailed
	wantStatus(t, run(t, FargateCheck{}, eksSC(e, nil)), StatusWarn)
}

func TestLoadReleases(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/stable.txt" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("v1.35.2\n"))
	}))
	defer srv.Close()
	ctx := context.Background()

	r := LoadReleases(ctx, newSC(), srv.URL+"/stable.txt")
	if r.Err != nil || r.Latest.String() != "1.35" {
		t.Fatalf("stable: got %v, %v", r.Latest, r.Err)
	}
	if r := LoadReleases(ctx, newSC(), srv.URL+"/missing"); r.Err == nil || r.Latest != nil {
		t.Fatalf("want error for missing file, got %+v", r)
	}

	r = LoadReleases(ctx, eksSC(&fakeEKS{versions: []string{"1.32", "1.34", "1.33"}}, nil), "")
	if r.Err != nil || r.Latest.String() != "1.34" || len(r.EKS) != 3 {
		t.Fatalf("eks: got %+v", r)
	}
	if r := LoadReleases(ctx, eksSC(&fakeEKS{}, nil), ""); r.Err == nil {
		t.Fatal("want error when DescribeClusterVersions fails")
	}
}
