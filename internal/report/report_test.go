package report

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/smithy-go"
	"github.com/fatih/color"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/checks"
	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
	"github.com/mstrugarevic1/eks-upgrade-check/internal/plan"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func ptr[T any](v T) *T { return &v }

func day(s string) *time.Time { d, _ := time.Parse(time.DateOnly, s); return &d }

// sampleSnapshot is the sample cluster from the README: EKS 1.34 in extended support,
// two drain blockers, four warnings and an ENI quota that cannot be read.
func sampleSnapshot() *cluster.Snapshot {
	ready := []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	var nodes []corev1.Node
	for i := range 6 {
		nodes = append(nodes, corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "ip-10-0-1-" + string(rune('1'+i)), Labels: map[string]string{checks.NodegroupLabel: "ng-default"}},
			Status:     corev1.NodeStatus{Conditions: ready, Allocatable: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("29")}},
		})
	}
	for _, name := range []string{"ip-10-0-9-1", "ip-10-0-9-2"} {
		nodes = append(nodes, corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{Conditions: ready}})
	}

	deploy := func(ns, name string, replicas int32, labels, selector map[string]string) appsv1.Deployment {
		return appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: appsv1.DeploymentSpec{Replicas: ptr(replicas), Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{NodeSelector: selector},
			}},
			Status: appsv1.DeploymentStatus{AvailableReplicas: replicas},
		}
	}
	pdb := func(ns, name string, allowed, expected int32, maxUnavailable intstr.IntOrString, labels map[string]string) policyv1.PodDisruptionBudget {
		return policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       policyv1.PodDisruptionBudgetSpec{MaxUnavailable: &maxUnavailable, Selector: &metav1.LabelSelector{MatchLabels: labels}},
			Status:     policyv1.PodDisruptionBudgetStatus{ExpectedPods: expected, CurrentHealthy: expected, DisruptionsAllowed: allowed},
		}
	}
	pod := func(ns, name, owner string, labels map[string]string) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels, OwnerReferences: []metav1.OwnerReference{{Kind: owner}},
				CreationTimestamp: metav1.NewTime(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
	}
	api := map[string]string{"app": "api"}
	redis := map[string]string{"app": "redis"}
	webhook := func(kind, config, name string) cluster.Webhook {
		return cluster.Webhook{Kind: kind, Config: config, Name: name, Service: config + "/" + config, ReadyEndpoints: 2}
	}
	insight := func(name string) cluster.Insight {
		return cluster.Insight{Name: name, Status: "PASSING", LastRefresh: time.Date(2026, 12, 15, 3, 10, 0, 0, time.UTC)}
	}

	return &cluster.Snapshot{
		Context:     "prod",
		ClusterName: "prod",
		Region:      "eu-west-1",
		ScannedAt:   time.Date(2026, 12, 15, 14, 32, 0, 0, time.UTC),
		Current:     "1.34",
		Target:      "1.35",
		Latest:      "1.36",

		AWSIdentity: &cluster.AWSIdentity{Account: "123456789012", ARN: "arn:aws:sts::123456789012:assumed-role/admin/miro"},
		Cluster: &ekstypes.Cluster{
			Status:             ekstypes.ClusterStatusActive,
			UpgradePolicy:      &ekstypes.UpgradePolicyResponse{SupportType: ekstypes.SupportTypeExtended},
			ResourcesVpcConfig: &ekstypes.VpcConfigResponse{SubnetIds: []string{"subnet-0c1", "subnet-0c2"}},
		},
		Versions: map[string]ekstypes.ClusterVersionInformation{
			"1.34": {EndOfStandardSupportDate: day("2026-12-02"), EndOfExtendedSupportDate: day("2027-12-02")},
		},
		Insights: []cluster.Insight{
			insight("Deprecated APIs removed in Kubernetes v1.35"),
			insight("Kubelet version skew"),
			insight("EKS add-on version compatibility"),
			insight("Cluster health issues"),
			insight("kube-proxy version skew"),
		},
		Addons: []cluster.Addon{
			{Name: "vpc-cni", Version: "v1.19.2-eksbuild.1", Status: "ACTIVE", Default: "v1.20.1-eksbuild.1", Latest: "v1.20.1-eksbuild.1"},
			{Name: "kube-proxy", Version: "v1.34.1-eksbuild.2", Status: "ACTIVE", Default: "v1.35.0-eksbuild.1", Latest: "v1.35.0-eksbuild.1"},
		},
		SelfManagedAddons: []cluster.SelfManagedAddon{{
			Name: "coredns", Workload: "Deployment kube-system/coredns", Tag: "v1.11.3-eksbuild.2",
			Compatible: []string{"v1.12.4-eksbuild.1", "v1.12.3-eksbuild.1"}, Default: "v1.12.4-eksbuild.1",
		}},
		NodeGroups: []cluster.NodeGroup{{
			Name: "ng-default", AMIType: "AL2023_x86_64_STANDARD", ReleaseVersion: "1.34.2-20261101", Status: "ACTIVE",
			Subnets: []string{"subnet-0a", "subnet-0b", "subnet-0c"}, DesiredSize: 6, TargetRelease: "1.35.0-20261205",
		}},
		Subnets: map[string]cluster.Subnet{
			"subnet-0c1": {AZ: "eu-west-1a", Free: 250}, "subnet-0c2": {AZ: "eu-west-1b", Free: 250},
			"subnet-0a": {AZ: "eu-west-1a", Free: 80}, "subnet-0b": {AZ: "eu-west-1b", Free: 70}, "subnet-0c": {AZ: "eu-west-1c", Free: 62},
		},

		Nodes: nodes,
		Pods: []corev1.Pod{
			pod("shop", "api-6d8f9c7b5-x2kqp", "ReplicaSet", api),
			pod("cache", "redis-0", "StatefulSet", redis),
		},
		Deployments: []appsv1.Deployment{
			deploy("shop", "api", 3, api, map[string]string{checks.NodegroupLabel: "ng-default"}),
			deploy("shop", "admin-ui", 1, map[string]string{"app": "admin-ui"}, nil),
			deploy("batch", "report-worker", 2, map[string]string{"app": "report-worker"}, map[string]string{checks.HostnameLabel: "ip-10-0-2-17", checks.NodegroupLabel: "ng-default"}),
		},
		StatefulSets: []appsv1.StatefulSet{{
			ObjectMeta: metav1.ObjectMeta{Name: "redis", Namespace: "cache"},
			Spec:       appsv1.StatefulSetSpec{Replicas: ptr(int32(1)), Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: redis}}},
		}},
		PDBs: []policyv1.PodDisruptionBudget{
			pdb("cache", "redis", 0, 1, intstr.FromInt32(0), redis),
			pdb("shop", "api", 1, 3, intstr.FromInt32(1), api),
			pdb("shop", "api-legacy", 1, 3, intstr.FromInt32(1), api),
		},
		Webhooks: []cluster.Webhook{
			webhook("ValidatingWebhookConfiguration", "kyverno", "validate.kyverno.svc"),
			webhook("MutatingWebhookConfiguration", "kyverno", "mutate.kyverno.svc"),
			webhook("MutatingWebhookConfiguration", "aws-load-balancer-webhook", "mpod.elbv2.k8s.aws"),
		},
		Karpenter: &cluster.Karpenter{
			Namespace: "kube-system", Name: "karpenter", Tag: "1.9.0",
			NodePools:   []cluster.NodePool{{Name: "default", Limits: map[string]string{"cpu": "1000"}, Used: map[string]string{"cpu": "950"}}},
			NodeClasses: []cluster.EC2NodeClass{{Name: "default", AMITerms: []string{"al2023@latest"}}},
		},

		Errors: map[cluster.Source]error{
			cluster.SourceENIQuota: &cluster.CallError{Call: "servicequotas:GetServiceQuota", Err: &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized"}},
		},
	}
}

func build(s *cluster.Snapshot) *Report {
	results := checks.Run(s)
	steps, downtime := plan.Build(s, results)
	return New(s, results, steps, downtime)
}

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs; run go test ./internal/report -update and review the diff\n--- got\n%s", name, got)
	}
}

func TestTerminalGolden(t *testing.T) {
	color.NoColor = true
	var b bytes.Buffer
	Terminal(&b, build(sampleSnapshot()))
	golden(t, "terminal.golden", b.Bytes())
}

// noAWSSnapshot is the sample cluster scanned with expired AWS credentials.
func noAWSSnapshot() *cluster.Snapshot {
	s := sampleSnapshot()
	s.AWSIdentity, s.Cluster, s.Versions, s.Latest = nil, nil, nil, ""
	s.Insights, s.Addons, s.SelfManagedAddons, s.NodeGroups, s.Subnets = nil, nil, nil, nil, nil
	s.AWSError = &cluster.AWSUnavailableError{Reason: `no valid AWS credentials (ExpiredTokenException); run "aws sso login" or set AWS_PROFILE`}
	s.Errors = map[cluster.Source]error{}
	for _, src := range cluster.AWSSources {
		s.Errors[src] = s.AWSError
	}
	return s
}

func TestTerminalNoAWSGolden(t *testing.T) {
	color.NoColor = true
	var b bytes.Buffer
	Terminal(&b, build(noAWSSnapshot()))
	golden(t, "terminal_noaws.golden", b.Bytes())
}

func TestJSONNoAWS(t *testing.T) {
	var b bytes.Buffer
	if err := JSON(&b, build(noAWSSnapshot())); err != nil {
		t.Fatal(err)
	}
	var out struct {
		Cluster struct {
			AWSIdentity *AWSIdentity `json:"aws_identity"`
			AWSError    string       `json:"aws_error"`
		} `json:"cluster"`
	}
	if err := json.Unmarshal(b.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Cluster.AWSIdentity != nil || !strings.HasPrefix(out.Cluster.AWSError, "no valid AWS credentials") ||
		!strings.Contains(b.String(), `"aws_identity": null`) {
		t.Fatalf("unexpected JSON:\n%s", b.String())
	}
}

func TestJSONGolden(t *testing.T) {
	var b bytes.Buffer
	if err := JSON(&b, build(sampleSnapshot())); err != nil {
		t.Fatal(err)
	}
	golden(t, "report.json.golden", b.Bytes())
}

func TestOutcomePrecedence(t *testing.T) {
	for _, tc := range []struct {
		blockers, notChecked, warnings int
		result                         string
		code                           int
	}{
		{1, 1, 1, NotReady, 2},
		{0, 1, 1, Incomplete, 3},
		{0, 0, 1, ReadyWithWarnings, 1},
		{0, 0, 0, Ready, 0},
	} {
		result, code := Outcome(tc.blockers, tc.notChecked, tc.warnings)
		if result != tc.result || code != tc.code {
			t.Errorf("Outcome(%d, %d, %d) = %s, %d; want %s, %d", tc.blockers, tc.notChecked, tc.warnings, result, code, tc.result, tc.code)
		}
	}
}

func TestUpToDate(t *testing.T) {
	color.NoColor = true
	s := sampleSnapshot()
	s.Current, s.Target, s.Latest = "1.36", "", "1.36"
	s.Versions = nil
	r := New(s, nil, nil, nil)
	if r.Result != UpToDate || r.ExitCode != 0 {
		t.Fatalf("got %s %d", r.Result, r.ExitCode)
	}
	var b bytes.Buffer
	Terminal(&b, r)
	out := b.String()
	if !strings.HasSuffix(out, "\nAlready on the latest EKS version (1.36). Nothing to upgrade.\n") || strings.Contains(out, "CHECKS") {
		t.Fatalf("unexpected output:\n%s", out)
	}
}

func TestMissingSourcesLeaveFactsOut(t *testing.T) {
	color.NoColor = true
	s := sampleSnapshot()
	s.ClusterName, s.Region = "", ""
	for _, src := range cluster.AWSSources {
		s.Errors[src] = &cluster.CallError{Call: "setup", Err: os.ErrNotExist}
	}
	var b bytes.Buffer
	Terminal(&b, build(s))
	out := b.String()
	for _, absent := range []string{"Support", "Upgrade policy", "Node groups", "Add-ons", "Insights"} {
		if strings.Contains(out, "\n  "+absent+" ") {
			t.Errorf("fact %q should be left out:\n%s", absent, out)
		}
	}
	if !strings.HasPrefix(out, "eks-upgrade-check · context prod · ") || !strings.Contains(out, "exit code 2") {
		t.Fatalf("unexpected output:\n%s", out)
	}
}
