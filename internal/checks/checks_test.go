package checks

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/smithy-go"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

var testNow = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

// snap returns a Snapshot for 1.29 -> 1.30 with no errors.
func snap() *cluster.Snapshot {
	return &cluster.Snapshot{ClusterName: "prod", Region: "eu-west-1", Current: "1.29", Target: "1.30", ScannedAt: testNow, Errors: map[cluster.Source]error{}}
}

// run runs one check like Run does.
func run(c Check, s *cluster.Snapshot) Result {
	r := c.Run(s)
	r.Check = c.Name
	finish(&r)
	return r
}

func wantStatus(t *testing.T, r Result, want Status) {
	t.Helper()
	if r.Status != want {
		t.Fatalf("%s: status = %s, want %s; summary %q, findings: %+v", r.Check, r.Status, want, r.Summary, r.Findings)
	}
	for _, f := range r.Findings {
		if !strings.HasPrefix(f.Docs, "https://") {
			t.Errorf("%s: finding %s has no documentation link", r.Check, f.Resource())
		}
	}
}

func resources(fs []Finding) []string {
	var out []string
	for _, f := range fs {
		out = append(out, f.Resource())
	}
	return out
}

func ptr[T any](v T) *T { return &v }

func TestRunNotChecked(t *testing.T) {
	s := snap()
	s.Errors[cluster.SourceENIQuota] = &cluster.CallError{Call: "servicequotas:GetServiceQuota", Err: &smithy.GenericAPIError{Code: "AccessDeniedException"}}
	s.Errors[cluster.SourceFargate] = errors.New("cannot read the EKS cluster name; pass --cluster and --region")
	got := map[string]Result{}
	for _, r := range Run(s) {
		got[r.Check] = r
	}
	if len(got) != len(All()) {
		t.Fatalf("want every check, got %d", len(got))
	}
	if r := got["ENI quota"]; r.Status != StatusNotChecked || r.Summary != "not checked: AccessDeniedException (servicequotas:GetServiceQuota)" {
		t.Fatalf("ENI quota: %+v", r)
	}
	if r := got["Fargate"]; r.Status != StatusNotChecked || !strings.Contains(r.Summary, "--cluster and --region") {
		t.Fatalf("Fargate: %+v", r)
	}

	s.Errors[cluster.SourceInsights] = &cluster.AWSUnavailableError{Reason: "no valid AWS credentials (ExpiredTokenException)"}
	for _, r := range Run(s) {
		if r.Check == "Upgrade Insights" && r.Summary != "not checked: no AWS access (see CLUSTER)" {
			t.Fatalf("insights: %+v", r)
		}
	}
}

func TestReason(t *testing.T) {
	long := errors.New(strings.Repeat("dial tcp 10.0.0.1:443: i/o timeout ", 10) + "\nsecond line\nthird line")
	got := Reason(&cluster.CallError{Call: "list pods", Err: long})
	if strings.Contains(got, "\n") || len([]rune(got)) > 100 || !strings.HasSuffix(got, "…") {
		t.Fatalf("long error: %q", got)
	}
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("RBAC: access denied"))
	if got := Reason(&cluster.CallError{Call: "list pods", Err: forbidden}); got != "Forbidden (list pods)" {
		t.Fatalf("forbidden: %q", got)
	}
	if got := Reason(errors.New("short")); got != "short" {
		t.Fatal(got)
	}
}

func TestFinishSortsAndCounts(t *testing.T) {
	r := Result{Findings: []Finding{
		{Level: Warn, Kind: "Pod", Namespace: "b", Name: "x"},
		{Level: Block, Kind: "Pod", Namespace: "a", Name: "y"},
		{Level: Block, Kind: "Pod", Namespace: "a", Name: "b"},
	}}
	finish(&r)
	if r.Status != StatusBlock || r.Summary != "2 blockers, 1 warning" {
		t.Fatalf("got %s %q", r.Status, r.Summary)
	}
	if !slices.Equal(resources(r.Findings), []string{"Pod a/b", "Pod a/y", "Pod b/x"}) {
		t.Fatalf("order: %v", resources(r.Findings))
	}
	if got := (Finding{Kind: "Cluster subnets"}).Resource(); got != "Cluster subnets" {
		t.Fatal(got)
	}
}

func TestVersionCheck(t *testing.T) {
	day := func(s string) *time.Time { d, _ := time.Parse(time.DateOnly, s); return &d }
	for _, tc := range []struct {
		std, ext string
		status   Status
		message  string
	}{
		{"2025-03-23", "2026-03-23", StatusWarn, "extended support ended 2026-03-23"},
		{"2026-03-23", "2027-03-23", StatusWarn, "in extended support since 2026-03-23 (extra cost), ends 2027-03-23"},
		{"2027-01-10", "2028-01-10", StatusWarn, "standard support ends 2027-01-10"},
		{"2027-07-29", "2028-07-29", StatusOK, ""},
	} {
		s := snap()
		s.Versions = map[string]ekstypes.ClusterVersionInformation{"1.29": {EndOfStandardSupportDate: day(tc.std), EndOfExtendedSupportDate: day(tc.ext)}}
		r := run(versionCheck, s)
		wantStatus(t, r, tc.status)
		if tc.status == StatusOK {
			if r.Summary != "1.29, standard support until 2027-07-29" {
				t.Fatalf("summary %q", r.Summary)
			}
			continue
		}
		if r.Findings[0].Message != tc.message || r.Findings[0].Resource() != "EKS 1.29" {
			t.Fatalf("std %s: %+v", tc.std, r.Findings)
		}
	}
	r := run(versionCheck, snap())
	wantStatus(t, r, StatusOK)
	if r.Summary != "1.29, EKS returned no support dates" {
		t.Fatalf("no dates: %q", r.Summary)
	}
}

func TestVersionCheckWithoutDescribeCluster(t *testing.T) {
	s := snap()
	s.Errors[cluster.SourceEKSCluster] = errors.New("describe cluster failed")
	s.Versions = map[string]ekstypes.ClusterVersionInformation{"1.29": {
		EndOfStandardSupportDate: ptr(time.Date(2027, 7, 29, 0, 0, 0, 0, time.UTC)),
	}}
	for _, r := range Run(s) {
		if r.Check == versionCheck.Name && (r.Status != StatusOK || r.Summary != "1.29, standard support until 2027-07-29") {
			t.Fatalf("version check: %+v", r)
		}
	}
}

func TestInsightsCheck(t *testing.T) {
	s := snap()
	s.Insights = []cluster.Insight{
		{Name: "ok", Status: "PASSING"},
		{Name: "Deprecated APIs", Status: "ERROR", Reason: "removed API in use", Recommendation: "do the thing",
			Resources:    []string{"r1", "r2", "r3", "r4", "r5", "r6", "r7"},
			Deprecations: []cluster.Deprecation{{Usage: "/apis/a/v1beta1/x", ReplacedWith: "/apis/a/v1/x", Clients: []cluster.Client{{UserAgent: "helm/3.14", Requests: 12}}}},
		},
		{Name: "Kubelet skew", Status: "WARNING", Reason: "skew"},
		{Name: "Addons", Status: "UNKNOWN"},
	}
	r := run(insightsCheck, s)
	wantStatus(t, r, StatusBlock)
	if r.Summary != "1 blocker, 2 warnings" {
		t.Fatalf("summary %q", r.Summary)
	}
	var blocker Finding
	for _, f := range r.Findings {
		if f.Level == Block {
			blocker = f
		}
		if f.Name == `"Addons"` && f.Message != "EKS could not evaluate this insight" {
			t.Fatalf("unknown: %+v", f)
		}
	}
	want := []string{"r1", "r2", "r3", "r4", "r5", "+2 more", "/apis/a/v1beta1/x → /apis/a/v1/x", "  helm/3.14: 12 requests in the last 30 days"}
	if blocker.Fix != "do the thing" || blocker.Resource() != `Insight "Deprecated APIs"` || !slices.Equal(blocker.Details, want) {
		t.Fatalf("blocker: %+v", blocker)
	}

	s.Insights = s.Insights[:1]
	r = run(insightsCheck, s)
	wantStatus(t, r, StatusOK)
	if r.Summary != "1 of 1 passing for 1.30" {
		t.Fatalf("summary %q", r.Summary)
	}

	s.Insights = nil
	wantStatus(t, run(insightsCheck, s), StatusWarn)
}

func node(name string, ready bool, labels map[string]string) corev1.Node {
	st := corev1.ConditionTrue
	if !ready {
		st = corev1.ConditionFalse
	}
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: st}}},
	}
}

func TestNodesCheck(t *testing.T) {
	s := snap()
	s.Nodes = []corev1.Node{node("a", true, nil)}
	r := run(nodesCheck, s)
	wantStatus(t, r, StatusOK)
	if r.Summary != "1 node, all Ready and schedulable" {
		t.Fatalf("summary %q", r.Summary)
	}
	s.Nodes = []corev1.Node{node("a", false, nil)}
	wantStatus(t, run(nodesCheck, s), StatusWarn)
	cordoned := node("a", true, nil)
	cordoned.Spec.Unschedulable = true
	s.Nodes = []corev1.Node{cordoned}
	wantStatus(t, run(nodesCheck, s), StatusWarn)

	if SelfManaged(node("a", true, map[string]string{NodegroupLabel: "ng1"})) || !SelfManaged(node("b", true, nil)) {
		t.Fatal("SelfManaged")
	}
}

func deployment(ns, name string, replicas int32, spec corev1.PodSpec, labels map[string]string) appsv1.Deployment {
	return appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: appsv1.DeploymentSpec{Replicas: ptr(replicas), Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: spec,
		}},
		Status: appsv1.DeploymentStatus{AvailableReplicas: replicas},
	}
}

func TestPinnedWorkloads(t *testing.T) {
	required := func(key string, values ...string) *corev1.Affinity {
		return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: key, Operator: corev1.NodeSelectorOpIn, Values: values}}}},
		}}}
	}
	preferred := &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{
		Weight: 1, Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: HostnameLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{"ip-1"}}}},
	}}}}
	s := snap()
	s.Deployments = []appsv1.Deployment{
		deployment("app", "by-selector", 2, corev1.PodSpec{NodeSelector: map[string]string{HostnameLabel: "ip-1"}}, nil),
		deployment("app", "by-affinity", 2, corev1.PodSpec{Affinity: required(HostnameLabel, "ip-2")}, nil),
		deployment("app", "by-nodename", 2, corev1.PodSpec{NodeName: "ip-3"}, nil),
		deployment("app", "ng-a", 2, corev1.PodSpec{NodeSelector: map[string]string{NodegroupLabel: "ng1"}}, nil),
		deployment("app", "ng-b", 2, corev1.PodSpec{NodeSelector: map[string]string{NodegroupLabel: "ng1"}, Affinity: required(NodegroupLabel, "ng1")}, nil),
		deployment("app", "preferred", 2, corev1.PodSpec{Affinity: preferred}, nil),
	}
	r := run(pinningCheck, s)
	wantStatus(t, r, StatusWarn)
	if !slices.Equal(resources(r.Findings), []string{"Deployment app/by-affinity", "Deployment app/by-nodename", "Deployment app/by-selector"}) {
		t.Fatalf("hostname pins: %v", resources(r.Findings))
	}
	if got := NodePins(s.Deployments[4].Spec.Template.Spec)[NodegroupLabel]; !slices.Equal(got, []string{"ng1"}) {
		t.Fatalf("node group pins: %v", got)
	}
}

func TestStuckTerminating(t *testing.T) {
	old := metav1.NewTime(testNow.Add(-2 * time.Hour))
	recent := metav1.NewTime(testNow.Add(-time.Minute))
	s := snap()
	s.Namespaces = []corev1.Namespace{{
		ObjectMeta: metav1.ObjectMeta{Name: "old-app", DeletionTimestamp: &old, Finalizers: []string{"x"}},
		Status: corev1.NamespaceStatus{Phase: corev1.NamespaceTerminating, Conditions: []corev1.NamespaceCondition{
			{Type: corev1.NamespaceFinalizersRemaining, Status: corev1.ConditionTrue, Message: "Some content in the namespace has finalizers remaining: example.com/cleanup in 1 resource instances"},
		}},
	}}
	s.Pods = []corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Name: "stuck", Namespace: "app", DeletionTimestamp: &old, Finalizers: []string{"example.com/cleanup"}}, Spec: corev1.PodSpec{NodeName: "ip-1"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "fresh", Namespace: "app", DeletionTimestamp: &recent, Finalizers: []string{"x"}}, Status: corev1.PodStatus{Phase: corev1.PodPending}},
	}
	r := run(workloadsCheck, s)
	wantStatus(t, r, StatusWarn)
	got := map[string]string{}
	for _, f := range r.Findings {
		got[f.Resource()] = f.Message
	}
	if len(got) != 2 ||
		got["Pod app/stuck"] != "Terminating for 2h0m0s on node ip-1; finalizers: example.com/cleanup" ||
		!strings.Contains(got["Namespace old-app"], "finalizers remaining: example.com/cleanup") {
		t.Fatalf("unexpected findings: %+v", r.Findings)
	}
}

func TestWorkloadsCheck(t *testing.T) {
	s := snap()
	s.Pods = []corev1.Pod{{
		ObjectMeta: metav1.ObjectMeta{Name: "new", Namespace: "app", CreationTimestamp: metav1.NewTime(testNow.Add(-time.Minute))},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}}
	wantStatus(t, run(workloadsCheck, s), StatusOK)

	dep := deployment("app", "web", 2, corev1.PodSpec{}, nil)
	dep.Status.AvailableReplicas = 0
	s.Deployments = []appsv1.Deployment{dep}
	s.Pods = []corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "crash", Namespace: "app", CreationTimestamp: metav1.NewTime(testNow)},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			}}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "stuck", Namespace: "app", CreationTimestamp: metav1.NewTime(testNow.Add(-10 * time.Minute))},
			Status:     corev1.PodStatus{Phase: corev1.PodPending},
		},
	}
	r := run(workloadsCheck, s)
	wantStatus(t, r, StatusWarn)
	if len(r.Findings) != 3 {
		t.Fatalf("want 3 findings, got %+v", r.Findings)
	}
}

func pdb(ns, name string, allowed int32, selector map[string]string) policyv1.PodDisruptionBudget {
	return policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       policyv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr(intstr.FromInt32(0)), Selector: &metav1.LabelSelector{MatchLabels: selector}},
		Status:     policyv1.PodDisruptionBudgetStatus{ExpectedPods: 1, CurrentHealthy: 1, DisruptionsAllowed: allowed},
	}
}

func TestDrainBlockers(t *testing.T) {
	app := map[string]string{"app": "web"}
	owned := []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "web-1"}}
	pod := func(name string, l map[string]string, owners []metav1.OwnerReference) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "app", Labels: l, OwnerReferences: owners}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	}

	s := snap()
	s.PDBs = []policyv1.PodDisruptionBudget{pdb("cache", "redis", 1, map[string]string{"app": "redis"})}
	r := run(drainCheck, s)
	wantStatus(t, r, StatusOK)
	if r.Summary != "1 PDB, all allow disruptions" {
		t.Fatalf("summary %q", r.Summary)
	}
	s.PDBs = []policyv1.PodDisruptionBudget{pdb("cache", "redis", 0, map[string]string{"app": "redis"})}
	r = run(drainCheck, s)
	wantStatus(t, r, StatusBlock)
	if r.Findings[0].Message != "maxUnavailable=0 with 1 healthy of 1 expected pods allows 0 disruptions" || r.Findings[0].Resource() != "PodDisruptionBudget cache/redis" {
		t.Fatalf("blocking PDB: %+v", r.Findings)
	}

	// Two PDBs on the same pods: one BLOCK per set of PDBs.
	s = snap()
	s.PDBs = []policyv1.PodDisruptionBudget{pdb("app", "a", 1, app), pdb("app", "b", 1, app)}
	s.Pods = []corev1.Pod{pod("web-x", app, owned)}
	r = run(drainCheck, s)
	wantStatus(t, r, StatusBlock)
	if len(r.Findings) != 1 || !strings.Contains(r.Findings[0].Message, "covered by 2 PodDisruptionBudgets (a, b)") {
		t.Fatalf("multiple PDBs: %+v", r.Findings)
	}

	s.Pods = append(s.Pods, pod("web-y", app, owned), pod("web-z", app, owned))
	r = run(drainCheck, s)
	if len(r.Findings) != 1 || r.Findings[0].Resource() != "Pod app/web-x" ||
		r.Findings[0].Message != "this and 2 other pods are covered by 2 PodDisruptionBudgets (a, b); the eviction API refuses to evict them" {
		t.Fatalf("grouped pods: %+v", r.Findings)
	}

	// The healthy count of an overlapping PDB can be out of date: only the overlap is
	// reported, unless the PDB never allows disruptions.
	stale := pdb("app", "a", 0, app)
	stale.Spec.MaxUnavailable, stale.Spec.MinAvailable = nil, ptr(intstr.FromInt32(1))
	stale.Status.ExpectedPods, stale.Status.CurrentHealthy = 2, 0
	s.PDBs[0] = stale
	if r = run(drainCheck, s); !slices.Equal(resources(r.Findings), []string{"Pod app/web-x"}) {
		t.Fatalf("stale PDB: %+v", r.Findings)
	}
	s.PDBs[0].Spec = pdb("app", "a", 0, app).Spec // maxUnavailable=0
	if r = run(drainCheck, s); len(r.Findings) != 2 {
		t.Fatalf("overlapping PDB with maxUnavailable=0: %+v", r.Findings)
	}
	s.PDBs[0] = pdb("app", "a", 1, app)

	// EKS Auto Mode on every node: WARN. With any other node: BLOCK.
	s.PDBs = append(s.PDBs, pdb("cache", "redis", 0, map[string]string{"app": "redis"}))
	s.Nodes = []corev1.Node{node("auto", true, map[string]string{ComputeTypeLabel: "auto"}), node("fg", true, map[string]string{ComputeTypeLabel: "fargate"})}
	r = run(drainCheck, s)
	wantStatus(t, r, StatusWarn)
	if len(r.Findings) != 2 {
		t.Fatalf("auto mode: %+v", r.Findings)
	}
	s.Nodes = append(s.Nodes, node("managed", true, map[string]string{NodegroupLabel: "ng"}))
	wantStatus(t, run(drainCheck, s), StatusBlock)

	// Bare pod: WARN. DaemonSet and mirror pods are ignored.
	ds := pod("node-agent", nil, []metav1.OwnerReference{{Kind: "DaemonSet", Name: "agent"}})
	mirror := pod("kube-proxy-x", nil, nil)
	mirror.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "x"}
	s = snap()
	s.Pods = []corev1.Pod{pod("debug", nil, nil), ds, mirror}
	r = run(drainCheck, s)
	wantStatus(t, r, StatusWarn)
	if !slices.Equal(resources(r.Findings), []string{"Pod app/debug"}) {
		t.Fatalf("bare pod: %+v", r.Findings)
	}

	s.PDBs = []policyv1.PodDisruptionBudget{pdb("app", "web", 0, app)}
	if !BlockedByPDB(s, "app", app) || BlockedByPDB(s, "app", map[string]string{"app": "solo"}) || BlockedByPDB(s, "other", app) {
		t.Fatal("BlockedByPDB")
	}
}

func TestWebhooksCheck(t *testing.T) {
	validating := cluster.Webhook{Kind: "ValidatingWebhookConfiguration", Config: "policy", Name: "validate.example.com", Service: "policy/webhook"}
	mutating := cluster.Webhook{Kind: "MutatingWebhookConfiguration", Config: "inject", Name: "mutate.example.com", Service: "policy/webhook"}
	ready := func(w cluster.Webhook) cluster.Webhook { w.ReadyEndpoints = 1; return w }
	url := cluster.Webhook{Kind: "ValidatingWebhookConfiguration", Config: "ext", Name: "ext.example.com"}

	cases := []struct {
		name     string
		hooks    []cluster.Webhook
		want     Status
		warnings []string
		summary  string
	}{
		{"validating without endpoints", []cluster.Webhook{validating}, StatusWarn, []string{"ValidatingWebhookConfiguration policy"}, ""},
		{"mutating without endpoints", []cluster.Webhook{mutating}, StatusWarn, []string{"MutatingWebhookConfiguration inject"}, ""},
		{"both kinds without endpoints", []cluster.Webhook{validating, mutating}, StatusWarn, []string{"MutatingWebhookConfiguration inject", "ValidatingWebhookConfiguration policy"}, ""},
		{"both kinds with ready endpoints", []cluster.Webhook{ready(validating), ready(mutating)}, StatusOK, nil, "2 fail-closed, all with ready endpoints"},
		{"no fail-closed webhooks", nil, StatusOK, nil, "no fail-closed webhooks"},
		{"external URL", []cluster.Webhook{ready(validating), url}, StatusOK, nil, "1 fail-closed, all with ready endpoints; 1 with an external URL (not checked)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := snap()
			s.Webhooks = tc.hooks
			r := run(webhooksCheck, s)
			wantStatus(t, r, tc.want)
			if !slices.Equal(resources(r.Findings), tc.warnings) {
				t.Fatalf("warnings = %v, want %v", resources(r.Findings), tc.warnings)
			}
			if tc.summary != "" && r.Summary != tc.summary {
				t.Fatalf("summary %q", r.Summary)
			}
		})
	}
	s := snap()
	s.Webhooks = []cluster.Webhook{validating}
	if m := run(webhooksCheck, s).Findings[0].Message; m != "fail-closed validating webhook validate.example.com, service policy/webhook has no ready endpoints" {
		t.Fatal(m)
	}
}

func TestAddonsCheck(t *testing.T) {
	s := snap()
	s.Addons = []cluster.Addon{{Name: "vpc-cni", Version: "v1.15.0-eksbuild.1", Status: "ACTIVE", Default: "v1.18.0-eksbuild.1"}}
	r := run(addonsCheck, s)
	wantStatus(t, r, StatusOK)
	if r.Summary != "1 managed, 0 self-managed, all compatible" {
		t.Fatalf("summary %q", r.Summary)
	}
	s.Addons[0].Status = "DEGRADED"
	wantStatus(t, run(addonsCheck, s), StatusWarn)

	for _, tc := range []struct{ tag, message string }{
		{"v1.10.1-eksbuild.1", "version is not listed as compatible with Kubernetes 1.30"},
		{"latest", "cannot parse version from image tag"},
	} {
		s := snap()
		s.SelfManagedAddons = []cluster.SelfManagedAddon{
			{Name: "coredns", Tag: tc.tag, Compatible: []string{"v1.11.1-eksbuild.4"}, Default: "v1.11.1-eksbuild.4"},
			// kube-proxy matches on the base version.
			{Name: "kube-proxy", Tag: "v1.30.0-minimal-eksbuild.2", Compatible: []string{"v1.30.0-eksbuild.3"}},
		}
		r := run(addonsCheck, s)
		wantStatus(t, r, StatusWarn)
		if len(r.Findings) != 1 || r.Findings[0].Message != tc.message || r.Findings[0].Resource() != "Self-managed add-on coredns "+tc.tag {
			t.Fatalf("tag %s: %+v", tc.tag, r.Findings)
		}
	}
}

func TestAMIsCheck(t *testing.T) {
	s := snap()
	s.NodeGroups = []cluster.NodeGroup{
		{Name: "ng1", AMIType: "AL2023_x86_64_STANDARD", TargetRelease: "1.30.8-20261205"},
		{Name: "br", AMIType: "BOTTLEROCKET_ARM_64", TargetRelease: "1.30.0-abc123"},
	}
	r := run(amisCheck, s)
	wantStatus(t, r, StatusOK)
	if r.Summary != "AMI published for 1.30 for every node group" {
		t.Fatalf("summary %q", r.Summary)
	}

	s.NodeGroups = append(s.NodeGroups, cluster.NodeGroup{Name: "al2", AMIType: "AL2_x86_64", TargetReleaseMissing: true}, cluster.NodeGroup{Name: "custom", AMIType: "CUSTOM"})
	r = run(amisCheck, s)
	wantStatus(t, r, StatusWarn)
	if len(r.Findings) != 1 || r.Findings[0].Message != "no AL2_x86_64 release published for Kubernetes 1.30" || r.Findings[0].Resource() != "Node group al2" {
		t.Fatalf("unexpected findings: %+v", r.Findings)
	}
}

func TestKarpenterCheck(t *testing.T) {
	s := snap()
	wantStatus(t, run(karpenterCheck, s), StatusNotUsed)

	s.Karpenter = &cluster.Karpenter{Namespace: "kube-system", Name: "karpenter", Tag: "0.36.2"}
	r := run(karpenterCheck, s)
	wantStatus(t, r, StatusBlock) // 1.30 needs >= 0.37
	if r.Findings[0].Message != "Karpenter v0.36.2; Kubernetes 1.30 requires Karpenter 0.37.0 or newer" {
		t.Fatal(r.Findings[0].Message)
	}

	s.Karpenter.Tag = "1.0.5"
	r = run(karpenterCheck, s)
	wantStatus(t, r, StatusOK)
	if r.Summary != "v1.0.5, compatible with 1.30" {
		t.Fatalf("summary %q", r.Summary)
	}

	s.Karpenter.Tag = "latest"
	wantStatus(t, run(karpenterCheck, s), StatusWarn)

	s.Karpenter.Tag = "1.0.5"
	s.Target = "1.99" // no matrix entry
	wantStatus(t, run(karpenterCheck, s), StatusWarn)
}

func TestEC2NodeClasses(t *testing.T) {
	s := snap()
	s.Karpenter = &cluster.Karpenter{Tag: "1.0.5", NodeClasses: []cluster.EC2NodeClass{
		{Name: "latest", AMITerms: []string{"al2023@latest"}},
		{Name: "pinned", AMITerms: []string{"al2023@v20261101"}},
		{Name: "by-id", AMITerms: []string{"ami-0123"}},
	}}
	r := run(karpenterCheck, s)
	if !slices.Equal(resources(r.Findings), []string{"EC2NodeClass by-id", "EC2NodeClass pinned"}) {
		t.Fatalf("got %v", resources(r.Findings))
	}
}

func TestNodePoolLimits(t *testing.T) {
	s := snap()
	s.Karpenter = &cluster.Karpenter{Tag: "1.0.5", NodePools: []cluster.NodePool{
		{Name: "full", Limits: map[string]string{"cpu": "1000", "memory": "1000Gi"}, Used: map[string]string{"cpu": "950", "memory": "100Gi"}},
		{Name: "half", Limits: map[string]string{"cpu": "1000"}, Used: map[string]string{"cpu": "500"}},
		{Name: "unlimited", Used: map[string]string{"cpu": "5000"}},
	}}
	r := run(karpenterCheck, s)
	if len(r.Findings) != 1 || r.Findings[0].Resource() != "NodePool full" || r.Findings[0].Message != "cpu in use 950 of limit 1000 (95%); drift replacement may stall" {
		t.Fatalf("unexpected findings: %+v", r.Findings)
	}
}

func TestSubnetsCheck(t *testing.T) {
	podsNode := func(name, group string, pods int64) corev1.Node {
		n := node(name, true, map[string]string{NodegroupLabel: group})
		n.Status.Allocatable = corev1.ResourceList{corev1.ResourcePods: *resource.NewQuantity(pods, resource.DecimalSI)}
		return n
	}
	base := func() *cluster.Snapshot {
		s := snap()
		s.Cluster = &ekstypes.Cluster{ResourcesVpcConfig: &ekstypes.VpcConfigResponse{SubnetIds: []string{"subnet-a", "subnet-b"}}}
		s.NodeGroups = []cluster.NodeGroup{{Name: "ng1", Subnets: []string{"subnet-c", "subnet-d", "subnet-e"}, DesiredSize: 6}}
		s.Subnets = map[string]cluster.Subnet{
			"subnet-a": {AZ: "a", Free: 100}, "subnet-b": {AZ: "b", Free: 100},
			"subnet-c": {AZ: "a", Free: 100}, "subnet-d": {AZ: "b", Free: 60}, "subnet-e": {AZ: "c", Free: 52},
		}
		s.Nodes = []corev1.Node{podsNode("n1", "ng1", 29), podsNode("n2", "ng1", 17)}
		return s
	}

	r := run(subnetsCheck, base())
	wantStatus(t, r, StatusOK)
	if r.Summary != "ng1 needs ~180 free IPs, has 212" { // 3 AZs: surge 6 × 30 IPs
		t.Fatalf("summary %q", r.Summary)
	}

	s := base()
	s.Subnets["subnet-e"] = cluster.Subnet{AZ: "c", Free: 0}
	r = run(subnetsCheck, s)
	wantStatus(t, r, StatusWarn)
	if r.Findings[0].Message != "rolling update can start up to 6 nodes × 30 IPs = 180; the subnets of ng1 have 160 free" {
		t.Fatal(r.Findings[0].Message)
	}

	// maxUnavailablePercentage larger than 2 × AZs.
	s = base()
	s.NodeGroups[0].DesiredSize, s.NodeGroups[0].MaxUnavailablePercentage = 30, 33 // ceil(9.9) = 10
	r = run(subnetsCheck, s)
	if r.Findings[0].Message != "rolling update can start up to 10 nodes × 30 IPs = 300; the subnets of ng1 have 212 free" {
		t.Fatal(r.Findings[0].Message)
	}

	// No nodes in the group: estimate skipped.
	s = base()
	s.Nodes = nil
	r = run(subnetsCheck, s)
	wantStatus(t, r, StatusOK)
	if r.Summary != "ng1 has no nodes, estimate skipped" {
		t.Fatalf("summary %q", r.Summary)
	}

	s = base()
	s.Subnets["subnet-a"] = cluster.Subnet{AZ: "a", Free: 2}
	r = run(subnetsCheck, s)
	wantStatus(t, r, StatusWarn)
	if !slices.Equal(resources(r.Findings), []string{"Subnet subnet-a"}) {
		t.Fatalf("one low cluster subnet: %v", resources(r.Findings))
	}
	s.Subnets["subnet-b"] = cluster.Subnet{AZ: "b", Free: 0}
	r = run(subnetsCheck, s)
	wantStatus(t, r, StatusBlock)
	if !slices.Equal(resources(r.Findings), []string{"Cluster subnets"}) {
		t.Fatalf("all low: %v", resources(r.Findings))
	}
}

func TestENIQuota(t *testing.T) {
	s := snap()
	s.ENIs, s.ENIQuota = 412, 5000
	r := run(eniCheck, s)
	wantStatus(t, r, StatusOK)
	if r.Summary != "412 of 5000 network interfaces used" {
		t.Fatalf("summary %q", r.Summary)
	}
	s.ENIs = 4500
	wantStatus(t, run(eniCheck, s), StatusWarn)
}

func TestFargateCheck(t *testing.T) {
	s := snap()
	wantStatus(t, run(fargateCheck, s), StatusNotUsed)

	s.FargateProfiles = []ekstypes.FargateProfile{{FargateProfileName: awssdk.String("default"), Status: ekstypes.FargateProfileStatusActive}}
	r := run(fargateCheck, s)
	wantStatus(t, r, StatusOK)
	if r.Summary != "1 profile active" {
		t.Fatalf("summary %q", r.Summary)
	}

	s.FargateProfiles[0].Status = ekstypes.FargateProfileStatusCreateFailed
	wantStatus(t, run(fargateCheck, s), StatusWarn)

	s.Pods = []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{FargateProfileLabel: "default"}}}, {}}
	if FargatePods(s) != 1 {
		t.Fatal("FargatePods")
	}
}

func TestStatusCheck(t *testing.T) {
	s := snap()
	s.Cluster = &ekstypes.Cluster{Status: ekstypes.ClusterStatusActive}
	s.NodeGroups = []cluster.NodeGroup{{Name: "ng1", Status: "ACTIVE"}}
	r := run(statusCheck, s)
	wantStatus(t, r, StatusOK)
	if r.Summary != "cluster and 1 node group ACTIVE" {
		t.Fatalf("summary %q", r.Summary)
	}

	s.NodeGroups[0].Status, s.NodeGroups[0].HealthIssues = "DEGRADED", []string{"AccessDenied: denied"}
	r = run(statusCheck, s)
	wantStatus(t, r, StatusWarn)
	if len(r.Findings) != 1 || r.Findings[0].Resource() != "Node group ng1" || !slices.Equal(r.Findings[0].Details, []string{"AccessDenied: denied"}) {
		t.Fatalf("findings: %+v", r.Findings)
	}

	s.Cluster.Status = ekstypes.ClusterStatusUpdating
	wantStatus(t, run(statusCheck, s), StatusBlock)
}

func TestAL2NodeClass(t *testing.T) {
	s := snap()
	s.Karpenter = &cluster.Karpenter{Tag: "1.9.0", NodeClasses: []cluster.EC2NodeClass{
		{Name: "al2", AMITerms: []string{"al2@latest"}},
		{Name: "al2023", AMITerms: []string{"al2023@latest"}},
	}}
	s.Target = "1.32"
	wantStatus(t, run(karpenterCheck, s), StatusOK)
	s.Target = "1.33"
	r := run(karpenterCheck, s)
	wantStatus(t, r, StatusBlock)
	if !slices.Equal(resources(r.Findings), []string{"EC2NodeClass al2"}) {
		t.Fatalf("got %v", resources(r.Findings))
	}
}

func TestPDBFix(t *testing.T) {
	minAvailable := func(v intstr.IntOrString) policyv1.PodDisruptionBudgetSpec {
		return policyv1.PodDisruptionBudgetSpec{MinAvailable: &v}
	}
	maxUnavailable := func(v intstr.IntOrString) policyv1.PodDisruptionBudgetSpec {
		return policyv1.PodDisruptionBudgetSpec{MaxUnavailable: &v}
	}
	for _, tc := range []struct {
		name              string
		spec              policyv1.PodDisruptionBudgetSpec
		healthy, expected int32
		want              string
	}{
		{"maxUnavailable 0", maxUnavailable(intstr.FromInt32(0)), 3, 3, "Set maxUnavailable to 1 or more. Adding replicas does not help while it is 0."},
		{"maxUnavailable 0%", maxUnavailable(intstr.FromString("0%")), 1, 1, "Set maxUnavailable to 1 or more. Adding replicas does not help while it is 0%. With 1 replica, the application is unavailable while its pod moves."},
		{"minAvailable 100%", minAvailable(intstr.FromString("100%")), 3, 3, "Lower minAvailable, or use maxUnavailable: 1 instead. Adding replicas does not help while it is 100%."},
		{"minAvailable 1 of 1", minAvailable(intstr.FromInt32(1)), 1, 1, "Lower minAvailable, or add replicas so that more pods run than it requires. With 1 replica, the application is unavailable while its pod moves."},
		{"unhealthy pods", minAvailable(intstr.FromInt32(2)), 2, 3, "Fix the pods that are not healthy first. If the PDB still allows 0 disruptions, relax it or add replicas."},
	} {
		p := policyv1.PodDisruptionBudget{Spec: tc.spec, Status: policyv1.PodDisruptionBudgetStatus{CurrentHealthy: tc.healthy, ExpectedPods: tc.expected}}
		if got := pdbFix(p); got != tc.want {
			t.Errorf("%s: %q", tc.name, got)
		}
	}
}
