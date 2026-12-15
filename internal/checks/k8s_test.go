package checks

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	metafake "k8s.io/client-go/metadata/fake"
	clienttesting "k8s.io/client-go/testing"
)

var testNow = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

func fixedNow() time.Time { return testNow }

func TestVersionCheck(t *testing.T) {
	c := VersionCheck{meta{"version", "", "k8s", 15}, fixedNow}

	sc := newSC() // 1.29
	sc.Releases = Releases{Latest: version.MustParseMajorMinor("1.35")}
	r := run(t, c, sc)
	wantStatus(t, r, StatusPass)
	if len(r.Findings) != 1 || r.Findings[0].Message != "6 minor versions behind 1.35 (latest stable release)" {
		t.Fatalf("unexpected findings: %+v", r.Findings)
	}

	sc.Releases = Releases{Err: errors.New("offline")}
	wantStatus(t, run(t, c, sc), StatusPass)

	day := func(s string) *time.Time { d, _ := time.Parse(time.DateOnly, s); return &d }
	sc.Provider = "eks"
	for _, tc := range []struct {
		std, ext string
		want     Severity
	}{
		{"2025-03-23", "2026-03-23", SeverityHigh},   // extended support ended
		{"2026-03-23", "2027-03-23", SeverityHigh},   // in extended support
		{"2027-01-10", "2028-01-10", SeverityMedium}, // standard support ends within 90 days
		{"2027-07-29", "2028-07-29", SeverityInfo},
	} {
		sc.Releases = Releases{Latest: version.MustParseMajorMinor("1.29"), EKS: map[string]ekstypes.ClusterVersionInformation{
			"1.29": {EndOfStandardSupportDate: day(tc.std), EndOfExtendedSupportDate: day(tc.ext)},
		}}
		r := run(t, c, sc)
		if len(r.Findings) != 1 || r.Findings[0].Severity != tc.want {
			t.Fatalf("std %s: want %s, got %+v", tc.std, tc.want, r.Findings)
		}
	}

	sc.Releases = Releases{Err: errors.New("access denied")}
	if _, err := c.Run(context.Background(), sc); err == nil {
		t.Fatal("want error when EKS versions cannot be read")
	}
}

func TestTargetCheck(t *testing.T) {
	c := TargetCheck{}
	sc := newSC()
	wantStatus(t, run(t, c, sc), StatusPass)

	sc.Releases = Releases{Latest: version.MustParseMajorMinor("1.29")}
	wantStatus(t, run(t, c, sc), StatusWarn)
	sc.Releases = Releases{}

	sc.TargetVersion = version.MustParseMajorMinor("1.31")
	wantStatus(t, run(t, c, sc), StatusBlock)

	sc.TargetVersion = version.MustParseMajorMinor("1.29")
	wantStatus(t, run(t, c, sc), StatusBlock)
}

func TestAPIsCheck(t *testing.T) {
	sc := newSC()
	sc.CurrentVersion = version.MustParseMajorMinor("1.31")
	sc.TargetVersion = version.MustParseMajorMinor("1.32")

	sc.KubeClient.Clientset.Discovery().(*fakediscovery.FakeDiscovery).Resources = []*metav1.APIResourceList{{
		GroupVersion: "flowcontrol.apiserver.k8s.io/v1",
		APIResources: []metav1.APIResource{{Name: "flowschemas", Kind: "FlowSchema"}},
	}}
	obj := &metav1.PartialObjectMetadata{
		TypeMeta: metav1.TypeMeta{APIVersion: "flowcontrol.apiserver.k8s.io/v1", Kind: "FlowSchema"},
		ObjectMeta: metav1.ObjectMeta{Name: "custom", Annotations: map[string]string{
			lastAppliedAnnotation: `{"apiVersion":"flowcontrol.apiserver.k8s.io/v1beta3","kind":"FlowSchema"}`,
		}},
	}
	scheme := metafake.NewTestScheme()
	_ = metav1.AddMetaToScheme(scheme)
	sc.KubeClient.Metadata = metafake.NewSimpleMetadataClient(scheme, obj)
	sc.KubeClient.RawGet = func(context.Context, string) ([]byte, error) {
		return []byte(`# HELP x
apiserver_requested_deprecated_apis{group="autoscaling",removed_release="",resource="horizontalpodautoscalers",subresource="",version="v2beta9"} 1
`), nil
	}

	r := run(t, APIsCheck{}, sc)
	wantStatus(t, r, StatusBlock)
	if len(r.Findings) != 2 {
		t.Fatalf("want 2 findings (manifest + metric), got %+v", r.Findings)
	}
}

func TestDeprecatedAPIMetricBlocks(t *testing.T) {
	sc := newSC()
	sc.KubeClient.RawGet = func(context.Context, string) ([]byte, error) {
		return []byte(`apiserver_requested_deprecated_apis{group="flowcontrol.apiserver.k8s.io",removed_release="1.29",resource="flowschemas",subresource="",version="v1beta2"} 1`), nil
	}
	f := deprecatedAPIRequests(context.Background(), sc)
	if len(f) != 1 || f[0].Severity != SeverityBlock {
		t.Fatalf("want one BLOCK finding, got %+v", f)
	}
}

func node(name, kubelet string, ready bool) *corev1.Node {
	st := corev1.ConditionTrue
	if !ready {
		st = corev1.ConditionFalse
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			NodeInfo:   corev1.NodeSystemInfo{KubeletVersion: kubelet},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: st}},
		},
	}
}

func TestNodesCheck(t *testing.T) {
	wantStatus(t, run(t, NodesCheck{}, newSC(node("a", "v1.29.3", true))), StatusPass)
	wantStatus(t, run(t, NodesCheck{}, newSC(node("a", "v1.28.3", true))), StatusWarn)
	wantStatus(t, run(t, NodesCheck{}, newSC(node("a", "v1.29.3", false))), StatusWarn)
	wantStatus(t, run(t, NodesCheck{}, newSC(node("a", "v1.26.1-eks-1", true))), StatusBlock)
}

func TestPinnedWorkloads(t *testing.T) {
	deploy := func(name string, spec corev1.PodSpec) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "app"}, Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: spec}}}
	}
	required := func(key string, values ...string) *corev1.Affinity {
		return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: key, Operator: corev1.NodeSelectorOpIn, Values: values}}}},
		}}}
	}
	preferred := &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{
		Weight: 1, Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: hostnameLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{"ip-1"}}}},
	}}}}

	sc := newSC(
		deploy("by-selector", corev1.PodSpec{NodeSelector: map[string]string{hostnameLabel: "ip-1"}}),
		deploy("by-affinity", corev1.PodSpec{Affinity: required(hostnameLabel, "ip-2")}),
		deploy("by-nodename", corev1.PodSpec{NodeName: "ip-3"}),
		deploy("ng-a", corev1.PodSpec{NodeSelector: map[string]string{nodegroupLabel: "ng1"}}),
		deploy("ng-b", corev1.PodSpec{NodeSelector: map[string]string{nodegroupLabel: "ng1"}, Affinity: required(nodegroupLabel, "ng1")}),
		deploy("preferred", corev1.PodSpec{Affinity: preferred}),
	)
	findings, err := pinnedWorkloads(context.Background(), sc)
	if err != nil {
		t.Fatal(err)
	}
	var high []string
	var plan []Finding
	for _, f := range findings {
		if f.Severity == SeverityHigh {
			high = append(high, f.Resource)
		}
		if f.Plan {
			plan = append(plan, f)
		}
	}
	slices.Sort(high)
	if !slices.Equal(high, []string{"Deployment/by-affinity", "Deployment/by-nodename", "Deployment/by-selector"}) {
		t.Fatalf("hostname pins: got %v", high)
	}
	if len(plan) != 1 || plan[0].Resource != "Node group ng1" || !strings.HasPrefix(plan[0].Message, "2 workloads") {
		t.Fatalf("node group pins: got %+v", plan)
	}
}

func TestStuckTerminating(t *testing.T) {
	c := WorkloadsCheck{now: fixedNow}
	old := metav1.NewTime(testNow.Add(-2 * time.Hour))
	recent := metav1.NewTime(testNow.Add(-time.Minute))
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "old-app", DeletionTimestamp: &old, Finalizers: []string{"x"}},
		Status: corev1.NamespaceStatus{Phase: corev1.NamespaceTerminating, Conditions: []corev1.NamespaceCondition{
			{Type: corev1.NamespaceFinalizersRemaining, Status: corev1.ConditionTrue, Message: "Some content in the namespace has finalizers remaining: example.com/cleanup in 1 resource instances"},
		}},
	}
	stuck := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "stuck", Namespace: "app", DeletionTimestamp: &old, Finalizers: []string{"example.com/cleanup"}}, Spec: corev1.PodSpec{NodeName: "ip-1"}}
	fresh := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "fresh", Namespace: "app", DeletionTimestamp: &recent, Finalizers: []string{"x"}}, Status: corev1.PodStatus{Phase: corev1.PodPending}}

	r := run(t, c, newSC(ns, stuck, fresh))
	wantStatus(t, r, StatusWarn)
	got := map[string]string{}
	for _, f := range r.Findings {
		got[f.Resource] = f.Message
	}
	if len(got) != 2 ||
		got["Pod/stuck"] != "Terminating for 2h0m0s on node ip-1; finalizers: example.com/cleanup" ||
		!strings.Contains(got["Namespace/old-app"], "finalizers remaining: example.com/cleanup") {
		t.Fatalf("unexpected findings: %+v", r.Findings)
	}
}

func TestPDBCheck(t *testing.T) {
	pdb := func(allowed int32) *policyv1.PodDisruptionBudget {
		return &policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{Name: "redis", Namespace: "cache"},
			Spec:       policyv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr(intstr.FromInt32(0))},
			Status:     policyv1.PodDisruptionBudgetStatus{ExpectedPods: 1, CurrentHealthy: 1, DisruptionsAllowed: allowed},
		}
	}
	wantStatus(t, run(t, PDBCheck{}, newSC(pdb(1))), StatusPass)
	wantStatus(t, run(t, PDBCheck{}, newSC(pdb(0))), StatusBlock)
}

func TestDrainRisks(t *testing.T) {
	app := map[string]string{"app": "web"}
	owned := []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "web-1"}}
	pdb := func(name string, allowed int32) *policyv1.PodDisruptionBudget {
		return &policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "app"},
			Spec:       policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: app}},
			Status:     policyv1.PodDisruptionBudgetStatus{ExpectedPods: 2, CurrentHealthy: 2, DisruptionsAllowed: allowed},
		}
	}
	pod := func(name string, l map[string]string, owners []metav1.OwnerReference) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "app", Labels: l, OwnerReferences: owners}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	}
	deploy := func(name string, replicas int32, l map[string]string) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "app"}, Spec: appsv1.DeploymentSpec{
			Replicas: ptr(replicas), Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: l}},
		}}
	}

	// Two PDBs on the same pods: BLOCK per pod.
	r := run(t, PDBCheck{}, newSC(pdb("a", 1), pdb("b", 1), pod("web-x", app, owned), deploy("web", 2, app)))
	wantStatus(t, r, StatusBlock)
	if len(r.Findings) != 1 || !strings.Contains(r.Findings[0].Message, "covered by 2 PodDisruptionBudgets (a, b)") {
		t.Fatalf("multiple PDBs: unexpected findings: %+v", r.Findings)
	}

	// Bare pod: MEDIUM. DaemonSet and mirror pods are ignored.
	ds := pod("node-agent", nil, []metav1.OwnerReference{{Kind: "DaemonSet", Name: "agent"}})
	mirror := pod("kube-proxy-x", nil, nil)
	mirror.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "x"}
	r = run(t, PDBCheck{}, newSC(pod("debug", nil, nil), ds, mirror))
	wantStatus(t, r, StatusWarn)
	if len(r.Findings) != 1 || r.Findings[0].Resource != "Pod/debug" {
		t.Fatalf("bare pod: unexpected findings: %+v", r.Findings)
	}

	// Single replica: INFO in the plan, unless a blocking PDB already reports it.
	r = run(t, PDBCheck{}, newSC(deploy("solo", 1, map[string]string{"app": "solo"}), deploy("web", 1, app), pdb("web", 0)))
	var plan []string
	for _, f := range r.Findings {
		if f.Plan {
			plan = append(plan, f.Resource)
		}
	}
	if !slices.Equal(plan, []string{"Deployment/solo"}) {
		t.Fatalf("single replica: plan %v, findings %+v", plan, r.Findings)
	}
}

func TestWorkloadsCheck(t *testing.T) {
	c := WorkloadsCheck{now: fixedNow}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "app"},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr(int32(2))},
	}
	crash := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "crash", Namespace: "app", CreationTimestamp: metav1.NewTime(testNow)},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		}}},
	}
	freshPending := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "new", Namespace: "app", CreationTimestamp: metav1.NewTime(testNow.Add(-time.Minute))},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}

	wantStatus(t, run(t, c, newSC(freshPending)), StatusPass)
	r := run(t, c, newSC(dep, crash))
	wantStatus(t, r, StatusWarn)
	if len(r.Findings) != 2 {
		t.Fatalf("want 2 findings, got %+v", r.Findings)
	}
}

func TestWebhooksCheck(t *testing.T) {
	svc := admissionv1.WebhookClientConfig{Service: &admissionv1.ServiceReference{Namespace: "policy", Name: "webhook"}}
	validating := &admissionv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "policy"},
		Webhooks:   []admissionv1.ValidatingWebhook{{Name: "validate.example.com", FailurePolicy: ptr(admissionv1.Fail), ClientConfig: svc}},
	}
	mutating := &admissionv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "inject"},
		Webhooks:   []admissionv1.MutatingWebhook{{Name: "mutate.example.com", ClientConfig: svc}}, // nil policy defaults to Fail
	}
	ignored := &admissionv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "optional"},
		Webhooks:   []admissionv1.MutatingWebhook{{Name: "optional.example.com", FailurePolicy: ptr(admissionv1.Ignore), ClientConfig: svc}},
	}
	readySlice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "webhook-abc", Namespace: "policy", Labels: map[string]string{discoveryv1.LabelServiceName: "webhook"}},
		Endpoints:  []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.1"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr(true)}}},
	}

	cases := []struct {
		name string
		objs []runtime.Object
		want Status
		high []string // resources expected as HIGH findings
	}{
		{"validating without endpoints", []runtime.Object{validating}, StatusWarn, []string{"ValidatingWebhookConfiguration/policy (validate.example.com)"}},
		{"mutating without endpoints", []runtime.Object{mutating}, StatusWarn, []string{"MutatingWebhookConfiguration/inject (mutate.example.com)"}},
		{"both kinds without endpoints", []runtime.Object{validating, mutating}, StatusWarn, []string{
			"ValidatingWebhookConfiguration/policy (validate.example.com)", "MutatingWebhookConfiguration/inject (mutate.example.com)",
		}},
		{"both kinds with ready endpoints", []runtime.Object{validating, mutating, readySlice}, StatusPass, nil},
		{"mutating with failurePolicy Ignore", []runtime.Object{ignored}, StatusPass, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := run(t, WebhooksCheck{}, newSC(tc.objs...))
			wantStatus(t, r, tc.want)
			var high []string
			for _, f := range r.Findings {
				if f.Severity == SeverityHigh {
					high = append(high, f.Resource)
				}
			}
			if !slices.Equal(high, tc.high) {
				t.Fatalf("HIGH findings = %v, want %v", high, tc.high)
			}
		})
	}
}

func TestKarpenterCheck(t *testing.T) {
	karp := func(image string) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "karpenter", Namespace: "kube-system", Labels: map[string]string{"app.kubernetes.io/name": "karpenter"}},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "controller", Image: image}},
			}}},
		}
	}
	sc := newSC()
	wantStatus(t, run(t, KarpenterCheck{}, sc), StatusSkip) // no provider

	sc.Provider = "eks"
	wantStatus(t, run(t, KarpenterCheck{}, sc), StatusSkip) // not installed

	sc = newSC(karp("public.ecr.aws/karpenter/controller:0.36.2@sha256:abc"))
	sc.Provider = "eks"
	wantStatus(t, run(t, KarpenterCheck{}, sc), StatusBlock) // 1.30 needs >= 0.37

	sc = newSC(karp("public.ecr.aws/karpenter/controller:1.0.5"))
	sc.Provider = "eks"
	wantStatus(t, run(t, KarpenterCheck{}, sc), StatusPass)
}

func TestEC2NodeClasses(t *testing.T) {
	nodeClass := func(name string, terms ...map[string]any) runtime.Object {
		var ts []any
		for _, t := range terms {
			ts = append(ts, t)
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "karpenter.k8s.aws/v1",
			"kind":       "EC2NodeClass",
			"metadata":   map[string]any{"name": name},
			"spec":       map[string]any{"amiSelectorTerms": ts},
		}}
	}
	sc := newSC()
	sc.KubeClient.Dynamic = newDynamic(
		nodeClass("latest", map[string]any{"alias": "al2023@latest"}),
		nodeClass("pinned", map[string]any{"alias": "al2023@v20261101"}),
		nodeClass("by-id", map[string]any{"id": "ami-0123"}),
	)
	findings, err := ec2NodeClasses(context.Background(), sc, "1.30")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Severity{}
	for _, f := range findings {
		got[f.Resource] = f.Severity
	}
	want := map[string]Severity{"EC2NodeClass/latest": SeverityInfo, "EC2NodeClass/pinned": SeverityMedium, "EC2NodeClass/by-id": SeverityMedium}
	if !maps.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	// CRD not installed: the API server returns 404.
	dyn := newDynamic()
	dyn.PrependReactor("list", "ec2nodeclasses", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(ec2NodeClassGVR.GroupResource(), "")
	})
	sc.KubeClient.Dynamic = dyn
	if findings, err := ec2NodeClasses(context.Background(), sc, "1.30"); err != nil || len(findings) != 0 {
		t.Fatalf("missing CRD: got %v, %v", findings, err)
	}
}

func TestNodePoolLimits(t *testing.T) {
	nodePool := func(name string, limits, used map[string]any) runtime.Object {
		spec := map[string]any{}
		if limits != nil {
			spec["limits"] = limits
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "karpenter.sh/v1",
			"kind":       "NodePool",
			"metadata":   map[string]any{"name": name},
			"spec":       spec,
			"status":     map[string]any{"resources": used},
		}}
	}
	sc := newSC()
	sc.KubeClient.Dynamic = newDynamic(
		nodePool("full", map[string]any{"cpu": "1000", "memory": "1000Gi"}, map[string]any{"cpu": "950", "memory": "100Gi"}),
		nodePool("half", map[string]any{"cpu": "1000"}, map[string]any{"cpu": "500"}),
		nodePool("unlimited", nil, map[string]any{"cpu": "5000"}),
	)
	findings, err := nodePoolLimits(context.Background(), sc)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Resource != "NodePool/full" || findings[0].Message != "cpu in use 950 of limit 1000 (95%); drift replacement may stall" {
		t.Fatalf("unexpected findings: %+v", findings)
	}
}

func TestImageTag(t *testing.T) {
	for in, want := range map[string]string{
		"registry:5000/karpenter/controller:1.2.0@sha256:x": "1.2.0",
		"karpenter/controller":                              "",
		"registry:5000/karpenter/controller":                "",
	} {
		if got := imageTag(in); got != want {
			t.Errorf("imageTag(%q) = %q, want %q", in, got, want)
		}
	}
}
