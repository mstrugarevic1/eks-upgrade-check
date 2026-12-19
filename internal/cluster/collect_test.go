package cluster

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
)

// stubEKS returns canned responses. Methods not overridden panic via the nil embedded interface.
type stubEKS struct {
	EKSAPI
	insightPages [][]ekstypes.InsightSummary
	described    []string // DescribeInsight IDs
	addons       []string
	addonVersion string
	versions     []string // DescribeAddonVersions result
	defaultAddon string
}

func (f *stubEKS) ListInsights(_ context.Context, in *eks.ListInsightsInput, _ ...func(*eks.Options)) (*eks.ListInsightsOutput, error) {
	page := 0
	if in.NextToken != nil {
		page = 1
	}
	out := &eks.ListInsightsOutput{Insights: f.insightPages[page]}
	if page+1 < len(f.insightPages) {
		out.NextToken = awssdk.String("next")
	}
	return out, nil
}

func (f *stubEKS) DescribeInsight(_ context.Context, in *eks.DescribeInsightInput, _ ...func(*eks.Options)) (*eks.DescribeInsightOutput, error) {
	f.described = append(f.described, *in.Id)
	var resources []ekstypes.InsightResourceDetail
	for i := range 7 {
		st := ekstypes.InsightStatusValueError
		if i == 0 {
			st = ekstypes.InsightStatusValuePassing
		}
		resources = append(resources, ekstypes.InsightResourceDetail{
			InsightStatus:         &ekstypes.InsightStatus{Status: st},
			KubernetesResourceUri: awssdk.String("/apis/flowcontrol.apiserver.k8s.io/v1beta3/flowschemas/f" + string(rune('0'+i))),
		})
	}
	return &eks.DescribeInsightOutput{Insight: &ekstypes.Insight{
		Id:             in.Id,
		Recommendation: awssdk.String("do the thing"),
		Resources:      resources,
		CategorySpecificSummary: &ekstypes.InsightCategorySpecificSummary{DeprecationDetails: []ekstypes.DeprecationDetail{{
			Usage:        awssdk.String("/apis/flowcontrol.apiserver.k8s.io/v1beta3/flowschemas"),
			ReplacedWith: awssdk.String("/apis/flowcontrol.apiserver.k8s.io/v1/flowschemas"),
			ClientStats:  []ekstypes.ClientStat{{UserAgent: awssdk.String("helm/3.14"), NumberOfRequestsLast30Days: 12}},
		}}},
	}}, nil
}

func (f *stubEKS) ListAddons(context.Context, *eks.ListAddonsInput, ...func(*eks.Options)) (*eks.ListAddonsOutput, error) {
	return &eks.ListAddonsOutput{Addons: f.addons}, nil
}

func (f *stubEKS) DescribeAddon(_ context.Context, in *eks.DescribeAddonInput, _ ...func(*eks.Options)) (*eks.DescribeAddonOutput, error) {
	return &eks.DescribeAddonOutput{Addon: &ekstypes.Addon{AddonName: in.AddonName, AddonVersion: &f.addonVersion, Status: ekstypes.AddonStatusActive}}, nil
}

func (f *stubEKS) DescribeAddonVersions(_ context.Context, in *eks.DescribeAddonVersionsInput, _ ...func(*eks.Options)) (*eks.DescribeAddonVersionsOutput, error) {
	var vs []ekstypes.AddonVersionInfo
	for _, v := range f.versions {
		vs = append(vs, ekstypes.AddonVersionInfo{AddonVersion: awssdk.String(v), Compatibilities: []ekstypes.Compatibility{
			{ClusterVersion: in.KubernetesVersion, DefaultVersion: v == f.defaultAddon},
		}})
	}
	return &eks.DescribeAddonVersionsOutput{Addons: []ekstypes.AddonInfo{{AddonVersions: vs}}}, nil
}

func (f *stubEKS) DescribeClusterVersions(context.Context, *eks.DescribeClusterVersionsInput, ...func(*eks.Options)) (*eks.DescribeClusterVersionsOutput, error) {
	var out []ekstypes.ClusterVersionInformation
	for _, v := range []string{"1.33", "1.35", "1.34"} {
		out = append(out, ekstypes.ClusterVersionInformation{ClusterVersion: awssdk.String(v)})
	}
	return &eks.DescribeClusterVersionsOutput{ClusterVersions: out}, nil
}

type stubSSM map[string]string

func (f stubSSM) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	v, ok := f[*in.Name]
	if !ok {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Value: &v}}, nil
}

type deniedQuotas struct{}

func (deniedQuotas) GetServiceQuota(context.Context, *servicequotas.GetServiceQuotaInput, ...func(*servicequotas.Options)) (*servicequotas.GetServiceQuotaOutput, error) {
	return nil, &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized"}
}

type stubEC2 struct{ EC2API }

func (stubEC2) DescribeNetworkInterfaces(context.Context, *ec2.DescribeNetworkInterfacesInput, ...func(*ec2.Options)) (*ec2.DescribeNetworkInterfacesOutput, error) {
	return &ec2.DescribeNetworkInterfacesOutput{NetworkInterfaces: make([]ec2types.NetworkInterface, 3)}, nil
}

func newCollector(e EKSAPI, objs ...runtime.Object) *collector {
	return &collector{
		ctx:  context.Background(),
		s:    &Snapshot{Current: "1.29", Target: "1.30", Errors: map[Source]error{}},
		kube: &Kube{Clientset: kubefake.NewClientset(objs...), Dynamic: newDynamic()},
		aws:  &AWS{EKS: e, ClusterName: "prod", Region: "eu-west-1"},
	}
}

func newDynamic(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{ec2NodeClassGVR: "EC2NodeClassList", nodePoolGVR: "NodePoolList"}, objs...)
}

func TestInsightsPagingAndDetails(t *testing.T) {
	summary := func(id string, st ekstypes.InsightStatusValue) ekstypes.InsightSummary {
		return ekstypes.InsightSummary{Id: awssdk.String(id), Name: awssdk.String("insight " + id), InsightStatus: &ekstypes.InsightStatus{Status: st}}
	}
	e := &stubEKS{insightPages: [][]ekstypes.InsightSummary{
		{summary("1", ekstypes.InsightStatusValuePassing)},
		{summary("2", ekstypes.InsightStatusValueError)},
	}}
	c := newCollector(e)
	c.insights()
	s := c.s
	if len(s.Insights) != 2 || !slices.Equal(e.described, []string{"2"}) {
		t.Fatalf("want both pages and one DescribeInsight, got %+v, described %v", s.Insights, e.described)
	}
	in := s.Insights[1]
	if in.Recommendation != "do the thing" || len(in.Resources) != 6 || len(in.Deprecations) != 1 || in.Deprecations[0].Clients[0].Requests != 12 {
		t.Fatalf("details: %+v", in)
	}
}

func TestAddonDefaultVersion(t *testing.T) {
	coredns := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "coredns", Namespace: "kube-system"},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "coredns", Image: "602401143452.dkr.ecr.eu-west-1.amazonaws.com/eks/coredns:v1.11.1-eksbuild.4"},
		}}}},
	}
	e := &stubEKS{addons: []string{"vpc-cni"}, addonVersion: "v1.15.0-eksbuild.1",
		versions: []string{"v1.18.0-eksbuild.1", "v1.19.1-eksbuild.2", "v1.15.0-eksbuild.1"}, defaultAddon: "v1.18.0-eksbuild.1"}
	c := newCollector(e, coredns)
	c.addons()
	if err := c.s.Failed(SourceAddons); err != nil {
		t.Fatal(err)
	}
	want := Addon{Name: "vpc-cni", Version: "v1.15.0-eksbuild.1", Status: "ACTIVE", Default: "v1.18.0-eksbuild.1", Latest: "v1.19.1-eksbuild.2"}
	if len(c.s.Addons) != 1 || c.s.Addons[0] != want {
		t.Fatalf("managed: %+v", c.s.Addons)
	}
	// kube-proxy and aws-node are not installed; vpc-cni is managed anyway.
	sm := c.s.SelfManagedAddons
	if len(sm) != 1 || sm[0].Name != "coredns" || sm[0].Tag != "v1.11.1-eksbuild.4" || sm[0].Default != "v1.18.0-eksbuild.1" || sm[0].Workload != "Deployment kube-system/coredns" {
		t.Fatalf("self-managed: %+v", sm)
	}
}

func TestAMIParameterNotFound(t *testing.T) {
	c := newCollector(nil)
	c.aws.SSM = stubSSM{
		"/aws/service/eks/optimized-ami/1.30/amazon-linux-2023/x86_64/standard/recommended/release_version": "1.30.8-20261205",
		"/aws/service/bottlerocket/aws-k8s-1.30/arm64/latest/image_version":                                 "1.30.0-abc123",
	}
	c.s.NodeGroups = []NodeGroup{
		{Name: "al2023", AMIType: "AL2023_x86_64_STANDARD"},
		{Name: "br", AMIType: "BOTTLEROCKET_ARM_64"},
		{Name: "al2", AMIType: "AL2_x86_64"},
		{Name: "custom", AMIType: "CUSTOM"},
	}
	c.amis()
	if err := c.s.Failed(SourceAMIs); err != nil {
		t.Fatal(err)
	}
	got := c.s.NodeGroups
	if got[0].TargetRelease != "1.30.8-20261205" || got[1].TargetRelease != "1.30.0-abc123" ||
		!got[2].TargetReleaseMissing || got[3].TargetRelease != "" || got[3].TargetReleaseMissing {
		t.Fatalf("unexpected node groups: %+v", got)
	}
}

func TestFailingSourceIsRecorded(t *testing.T) {
	c := newCollector(nil)
	c.aws.Quotas, c.aws.EC2 = deniedQuotas{}, stubEC2{}
	c.eniQuota()
	err := c.s.Errors[SourceENIQuota]
	var ce *CallError
	var ae smithy.APIError
	if !errors.As(err, &ce) || ce.Call != "servicequotas:GetServiceQuota" || !errors.As(err, &ae) || ae.ErrorCode() != "AccessDeniedException" {
		t.Fatalf("want a CallError with the API error, got %v", err)
	}

	// Kubernetes list failure.
	c = newCollector(nil)
	c.kube.Clientset.(*kubefake.Clientset).PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("denied"))
	})
	c.kubernetes()
	if c.s.Errors[SourcePods] == nil || c.s.Errors[SourceNodes] != nil {
		t.Fatalf("want only pods to fail, got %v", c.s.Errors)
	}
}

func TestEKSVersionsLatest(t *testing.T) {
	c := newCollector(&stubEKS{})
	c.eksVersions()
	if c.s.Latest != "1.35" || len(c.s.Versions) != 3 {
		t.Fatalf("got latest %q, %d versions", c.s.Latest, len(c.s.Versions))
	}
}

func TestPickTarget(t *testing.T) {
	for _, tc := range []struct{ flag, want, err string }{
		{"", "1.30", ""},
		{"1.30", "1.30", ""},
		{"1.29", "", "cluster is on 1.29; --target-version must be newer"},
		{"1.31", "", "EKS upgrades one minor version at a time; the next version is 1.30"},
		{"latest", "", "not a valid major.minor version"},
		{"1.3x", "", "not a valid major.minor version"},
		{"1.30.0", "", "not a valid major.minor version"},
	} {
		got, err := pickTarget("1.29", tc.flag)
		if got != tc.want || (tc.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("pickTarget(%q) = %q, %v; want %q, %q", tc.flag, got, err, tc.want, tc.err)
		}
	}
}

func TestWebhooks(t *testing.T) {
	svc := admissionv1.WebhookClientConfig{Service: &admissionv1.ServiceReference{Namespace: "policy", Name: "webhook"}}
	validating := &admissionv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "policy"},
		Webhooks:   []admissionv1.ValidatingWebhook{{Name: "validate.example.com", FailurePolicy: ptr(admissionv1.Fail), ClientConfig: svc}},
	}
	mutating := &admissionv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "inject"},
		Webhooks: []admissionv1.MutatingWebhook{
			{Name: "mutate.example.com", ClientConfig: svc}, // nil policy defaults to Fail
			{Name: "optional.example.com", FailurePolicy: ptr(admissionv1.Ignore), ClientConfig: svc},
		},
	}
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "webhook-abc", Namespace: "policy", Labels: map[string]string{discoveryv1.LabelServiceName: "webhook"}},
		Endpoints: []discoveryv1.Endpoint{
			{Addresses: []string{"10.0.0.1"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr(true)}},
			{Addresses: []string{"10.0.0.2"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr(false)}},
		},
	}
	c := newCollector(nil, validating, mutating, slice)
	c.webhooks()
	want := []Webhook{
		{Kind: "ValidatingWebhookConfiguration", Config: "policy", Name: "validate.example.com", Service: "policy/webhook", ReadyEndpoints: 1},
		{Kind: "MutatingWebhookConfiguration", Config: "inject", Name: "mutate.example.com", Service: "policy/webhook", ReadyEndpoints: 1},
	}
	if !slices.Equal(c.s.Webhooks, want) {
		t.Fatalf("got %+v", c.s.Webhooks)
	}
}

func TestKarpenter(t *testing.T) {
	karp := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "karpenter", Namespace: "kube-system", Labels: map[string]string{"app.kubernetes.io/name": "karpenter"}},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "controller", Image: "public.ecr.aws/karpenter/controller:1.9.0@sha256:abc"}},
		}}},
	}
	nodeClass := func(name string, term map[string]any) runtime.Object {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "karpenter.k8s.aws/v1", "kind": "EC2NodeClass", "metadata": map[string]any{"name": name},
			"spec": map[string]any{"amiSelectorTerms": []any{term}},
		}}
	}
	pool := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "karpenter.sh/v1", "kind": "NodePool", "metadata": map[string]any{"name": "default"},
		"spec":   map[string]any{"limits": map[string]any{"cpu": "1000"}},
		"status": map[string]any{"resources": map[string]any{"cpu": "950"}},
	}}

	c := newCollector(nil)
	c.s.Deployments = []appsv1.Deployment{*karp}
	c.kube.Dynamic = newDynamic(
		nodeClass("latest", map[string]any{"alias": "al2023@latest"}),
		nodeClass("by-id", map[string]any{"id": "ami-0123"}),
		nodeClass("by-tags", map[string]any{"tags": map[string]any{"x": "y"}}),
		pool,
	)
	c.karpenter()
	k := c.s.Karpenter
	if k == nil || k.Tag != "1.9.0" || len(k.NodePools) != 1 || k.NodePools[0].Limits["cpu"] != "1000" || k.NodePools[0].Used["cpu"] != "950" {
		t.Fatalf("got %+v", k)
	}
	var terms []string
	for _, nc := range k.NodeClasses {
		terms = append(terms, nc.Name+"="+strings.Join(nc.AMITerms, ","))
	}
	slices.Sort(terms)
	if !slices.Equal(terms, []string{"by-id=ami-0123", "by-tags=selector", "latest=al2023@latest"}) {
		t.Fatalf("node classes: %v", terms)
	}

	// CRDs not installed: the API server returns 404.
	dyn := newDynamic()
	for _, r := range []string{"nodepools", "ec2nodeclasses"} {
		dyn.PrependReactor("list", r, func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: r}, "")
		})
	}
	c = newCollector(nil)
	c.s.Deployments = []appsv1.Deployment{*karp}
	c.kube.Dynamic = dyn
	c.karpenter()
	if c.s.Errors[SourceKarpenter] != nil || c.s.Karpenter == nil || len(c.s.Karpenter.NodeClasses) != 0 {
		t.Fatalf("missing CRDs: %+v, %v", c.s.Karpenter, c.s.Errors)
	}

	// Not installed.
	c = newCollector(nil)
	c.karpenter()
	if c.s.Karpenter != nil {
		t.Fatal("want nil Karpenter without a controller deployment")
	}
}

func TestParseClusterName(t *testing.T) {
	cases := []struct {
		in, name, region, account string
		ok                        bool
	}{
		{"arn:aws:eks:eu-west-1:123456789012:cluster/prod", "prod", "eu-west-1", "123456789012", true},
		{"prod.us-east-1.eksctl.io", "prod", "us-east-1", "", true},
		{"kind-kind", "", "", "", false},
		{"arn:aws:iam::123456789012:role/x", "", "", "", false},
	}
	for _, c := range cases {
		name, region, account, ok := ParseClusterName(c.in)
		if name != c.name || region != c.region || account != c.account || ok != c.ok {
			t.Errorf("ParseClusterName(%q) = %q, %q, %q, %v", c.in, name, region, account, ok)
		}
	}
}

type stubSTS struct {
	account string
	err     error
}

func (f stubSTS) GetCallerIdentity(context.Context, *sts.GetCallerIdentityInput, ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &sts.GetCallerIdentityOutput{Account: &f.account, Arn: awssdk.String("arn:aws:sts::" + f.account + ":assumed-role/admin/miro")}, nil
}

// TestAWSUnavailable checks that a failed identity check fails every AWS source with
// one error and makes no other AWS call: the EKS, EC2, SSM and quota clients are nil
// and panic when called.
func TestAWSUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sts     stubSTS
		account string
		reason  string
	}{
		{"API error", stubSTS{err: &smithy.GenericAPIError{Code: "ExpiredTokenException", Message: "expired"}}, "",
			`no valid AWS credentials (ExpiredTokenException); run "aws sso login" or set AWS_PROFILE`},
		{"credential error", stubSTS{err: errors.New("failed to refresh cached credentials, the SSO session has expired or is invalid and needs a new login\nmore")}, "",
			`no valid AWS credentials (failed to refresh cached credentials, the SSO session has expired or is invalid…); run "aws sso login" or set AWS_PROFILE`},
		{"account mismatch", stubSTS{account: "111111111111"}, "222222222222",
			"AWS credentials are for account 111111111111, the cluster is in account 222222222222; set AWS_PROFILE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCollector(nil)
			c.aws = &AWS{STS: tc.sts, ClusterName: "prod", Region: "eu-west-1"}
			if err := c.collect(false, tc.account, nil); err != nil {
				t.Fatal(err)
			}
			s := c.s
			if s.AWSError == nil || s.AWSError.Reason != tc.reason || s.AWSIdentity != nil {
				t.Fatalf("AWSError = %v, identity %v", s.AWSError, s.AWSIdentity)
			}
			for _, src := range AWSSources {
				if s.Errors[src] != error(s.AWSError) {
					t.Errorf("%s: %v", src, s.Errors[src])
				}
			}
			if s.Errors[SourceNodes] != nil || s.Latest != "" {
				t.Fatalf("Kubernetes sources must still run; errors %v", s.Errors)
			}
		})
	}
}

func TestAWSIdentity(t *testing.T) {
	c := newCollector(nil)
	c.aws.STS = stubSTS{account: "123456789012"}
	if u := c.identity("123456789012"); u != nil {
		t.Fatal(u)
	}
	if id := c.s.AWSIdentity; id == nil || id.Account != "123456789012" || id.ARN != "arn:aws:sts::123456789012:assumed-role/admin/miro" {
		t.Fatalf("identity %+v", id)
	}
	// Unknown cluster account (eksctl name): no account check.
	c = newCollector(nil)
	c.aws.STS = stubSTS{account: "1"}
	if u := c.identity(""); u != nil {
		t.Fatal(u)
	}
}

func TestOneLine(t *testing.T) {
	if got := OneLine("first line\nsecond", 80); got != "first line" {
		t.Fatal(got)
	}
	if got := OneLine(strings.Repeat("x", 120), 100); len([]rune(got)) != 100 || !strings.HasSuffix(got, "…") {
		t.Fatal(got)
	}
}

func TestImageTag(t *testing.T) {
	for in, want := range map[string]string{
		"registry:5000/karpenter/controller:1.2.0@sha256:x": "1.2.0",
		"karpenter/controller":                              "",
		"registry:5000/karpenter/controller":                "",
	} {
		if got := ImageTag(in); got != want {
			t.Errorf("ImageTag(%q) = %q, want %q", in, got, want)
		}
	}
}

func ptr[T any](v T) *T { return &v }

func TestServerVersionHonorsContext(t *testing.T) {
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-done })) // never answers
	defer srv.Close()
	defer close(done)
	k := &Kube{Clientset: kubernetes.NewForConfigOrDie(&rest.Config{Host: srv.URL, Timeout: 10 * time.Second})}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := k.serverVersion(ctx); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}
}
