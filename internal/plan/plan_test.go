package plan

import (
	"errors"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/checks"
	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

func ptr[T any](v T) *T { return &v }

func snap() *cluster.Snapshot {
	return &cluster.Snapshot{ClusterName: "prod", Region: "eu-west-1", Current: "1.34", Target: "1.35", Errors: map[cluster.Source]error{}}
}

func deployment(ns, name string, replicas *int32, labels, nodeSelector map[string]string) appsv1.Deployment {
	return appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: appsv1.DeploymentSpec{Replicas: replicas, Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: labels},
			Spec:       corev1.PodSpec{NodeSelector: nodeSelector},
		}},
		Status: appsv1.DeploymentStatus{AvailableReplicas: 1},
	}
}

func titles(steps []Step) []string {
	var out []string
	for _, s := range steps {
		out = append(out, s.Title)
	}
	return out
}

func TestSteps(t *testing.T) {
	s := snap()
	s.Addons = []cluster.Addon{
		{Name: "vpc-cni", Version: "v1.19.2-eksbuild.1", Default: "v1.20.1-eksbuild.1", Configured: true},
		{Name: "kube-proxy", Version: "v1.35.0-eksbuild.1", Default: "v1.35.0-eksbuild.1"},        // already on the default
		{Name: "aws-ebs-csi-driver", Version: "v1.30.0-eksbuild.1", Latest: "v1.31.0-eksbuild.1"}, // no default
	}
	s.SelfManagedAddons = []cluster.SelfManagedAddon{{Name: "coredns", Tag: "v1.11.3-eksbuild.2", Default: "v1.12.4-eksbuild.1"}}
	s.NodeGroups = []cluster.NodeGroup{
		{Name: "ng-default", AMIType: "AL2023_x86_64_STANDARD", ReleaseVersion: "1.34.2-20261101", TargetRelease: "1.35.0-20261205"},
		{Name: "ng-custom", AMIType: "CUSTOM"},
		{Name: "ng-win", AMIType: "WINDOWS_CORE_2022_x86_64"},
	}
	s.Karpenter = &cluster.Karpenter{
		NodeClasses: []cluster.EC2NodeClass{{Name: "default", AMITerms: []string{"al2023@latest"}}, {Name: "gpu", AMITerms: []string{"ami-0123"}}},
		NodePools:   []cluster.NodePool{{Name: "gpu"}},
	}
	s.Deployments = []appsv1.Deployment{
		deployment("shop", "api", ptr(int32(3)), nil, map[string]string{checks.NodegroupLabel: "ng-default"}),
		deployment("batch", "report-worker", ptr(int32(2)), nil, map[string]string{checks.NodegroupLabel: "ng-default"}),
		deployment("ml", "trainer", ptr(int32(2)), nil, map[string]string{checks.NodepoolLabel: "gpu"}),
	}
	s.Nodes = []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "self-1"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "self-2"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "managed", Labels: map[string]string{checks.NodegroupLabel: "ng-default"}}},
	}
	s.Pods = []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: "fg", Labels: map[string]string{checks.FargateProfileLabel: "default"}}}}
	results := []checks.Result{{Findings: []checks.Finding{{Level: checks.Block}, {Level: checks.Block}, {Level: checks.Warn}}}}

	steps, _ := Build(s, results)
	want := []string{
		"Fix the 2 blockers",
		"Upgrade the control plane to 1.35",
		"Update the managed add-ons",
		"Update the managed node groups",
		"Karpenter nodes are replaced by drift after step 2 (EC2NodeClass default uses al2023@latest)",
		"Replace the 2 self-managed nodes yourself (new AMI in their launch template)",
		"Restart the 1 Fargate pod after step 2; they keep their kubelet version until recreated",
	}
	if !slices.Equal(titles(steps), want) {
		t.Fatalf("titles:\n%q\nwant\n%q", titles(steps), want)
	}
	if c := steps[1].Items[0].Command; c != "aws eks update-cluster-version --region eu-west-1 --name prod --kubernetes-version 1.35" {
		t.Fatal(c)
	}

	addons := steps[2]
	if len(addons.Items) != 2 || addons.Items[0].To != "v1.20.1-eksbuild.1" || addons.Items[1].To != "v1.31.0-eksbuild.1" ||
		addons.Items[0].Command != "aws eks update-addon --region eu-west-1 --cluster-name prod --addon-name vpc-cni --addon-version v1.20.1-eksbuild.1" {
		t.Fatalf("add-on items: %+v", addons.Items)
	}
	wantNotes := []string{
		"vpc-cni has custom configuration; check it with aws eks describe-addon-configuration --addon-name vpc-cni --addon-version v1.20.1-eksbuild.1",
		"Self-managed coredns: set the image tag to v1.12.4-eksbuild.1 yourself.",
	}
	if !slices.Equal(addons.Notes, wantNotes) {
		t.Fatalf("add-on notes: %q", addons.Notes)
	}

	ngs := steps[3]
	if len(ngs.Items) != 1 || ngs.Items[0].Command != "aws eks update-nodegroup-version --region eu-west-1 --cluster-name prod --nodegroup-name ng-default --kubernetes-version 1.35 --release-version 1.35.0-20261205" {
		t.Fatalf("node group items: %+v", ngs.Items)
	}
	wantNotes = []string{
		"ng-custom: update the AMI in the launch template yourself.",
		"ng-win: check the WINDOWS_CORE_2022_x86_64 release for 1.35 yourself.",
		"Pinned to ng-default (fine for this in-place update; change them before moving to a new node group): batch/report-worker, shop/api",
	}
	if !slices.Equal(ngs.Notes, wantNotes) {
		t.Fatalf("node group notes: %q", ngs.Notes)
	}

	wantNotes = []string{
		"Update amiSelectorTerms in EC2NodeClass gpu for 1.35; drift then replaces its nodes.",
		"Pinned to NodePool gpu (fine for drift; change them before moving to a new NodePool): ml/trainer",
	}
	if !slices.Equal(steps[4].Notes, wantNotes) {
		t.Fatalf("karpenter notes: %q", steps[4].Notes)
	}
}

func TestStepsLeftOut(t *testing.T) {
	// No blockers, nothing to update, and the AWS sources failed.
	s := snap()
	s.ClusterName, s.Region = "", ""
	for _, src := range cluster.AWSSources {
		s.Errors[src] = errors.New("no AWS")
	}
	s.Addons = []cluster.Addon{{Name: "vpc-cni", Version: "v1", Default: "v2"}} // ignored: addons failed
	s.Nodes = []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "self"}}}
	s.Pods = []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{checks.FargateProfileLabel: "x"}}}}
	steps, _ := Build(s, nil)
	want := []string{
		"Replace the 1 self-managed node yourself (new AMI in their launch template)",
		"Restart the 1 Fargate pod after the control plane upgrade; they keep their kubelet version until recreated",
	}
	if !slices.Equal(titles(steps), want) {
		t.Fatalf("titles: %q", titles(steps))
	}

	// Add-ons already on the default version: no step.
	s = snap()
	s.Addons = []cluster.Addon{{Name: "vpc-cni", Version: "v2", Default: "v2"}}
	steps, _ = Build(s, nil)
	if !slices.Equal(titles(steps), []string{"Upgrade the control plane to 1.35"}) {
		t.Fatalf("titles: %q", titles(steps))
	}
}

func TestDowntime(t *testing.T) {
	web := map[string]string{"app": "web"}
	s := snap()
	crashing := deployment("app", "crashing", ptr(int32(1)), nil, nil)
	crashing.Status.AvailableReplicas = 0
	s.Deployments = []appsv1.Deployment{
		crashing, // already down
		deployment("app", "solo", ptr(int32(1)), map[string]string{"app": "solo"}, nil),
		deployment("app", "default-replicas", nil, nil, nil),
		deployment("app", "web", ptr(int32(1)), web, nil), // covered by a blocking PDB
		deployment("app", "many", ptr(int32(3)), nil, nil),
		deployment("app", "scaled-down", ptr(int32(0)), nil, nil),
	}
	s.StatefulSets = []appsv1.StatefulSet{{
		ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "data"},
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr(int32(1))},
		Status:     appsv1.StatefulSetStatus{AvailableReplicas: 1},
	}}
	s.PDBs = []policyv1.PodDisruptionBudget{{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "app"},
		Spec:       policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: web}},
		Status:     policyv1.PodDisruptionBudgetStatus{ExpectedPods: 1, DisruptionsAllowed: 0},
	}}
	_, down := Build(s, nil)
	var got []string
	for _, d := range down {
		got = append(got, d.Resource+": "+d.Reason)
	}
	want := []string{"Deployment app/default-replicas: 1 replica", "Deployment app/solo: 1 replica", "StatefulSet data/db: 1 replica"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
}

func TestNeedsUpdate(t *testing.T) {
	for _, tc := range []struct {
		current, target string
		want            bool
	}{
		{"v1.19.2-eksbuild.1", "v1.20.1-eksbuild.1", true},
		{"v1.20.1-eksbuild.1", "v1.20.1-eksbuild.3", true},
		{"v1.20.1-eksbuild.1", "v1.20.1-eksbuild.1", false},
		{"v1.20.4-eksbuild.1", "v1.20.1-eksbuild.1", false}, // newer than the default
		{"v1.20.1", "v1.20.1-eksbuild.1", false},
		{"latest", "v1.20.1-eksbuild.1", true},
		{"v1.20.1-eksbuild.1", "", false},
	} {
		if got := needsUpdate(tc.current, tc.target); got != tc.want {
			t.Errorf("needsUpdate(%q, %q) = %v, want %v", tc.current, tc.target, got, tc.want)
		}
	}
}

func TestNodeGroupStepWithoutAMIRelease(t *testing.T) {
	s := snap()
	s.Errors[cluster.SourceAMIs] = errors.New("denied")
	s.NodeGroups = []cluster.NodeGroup{{Name: "ng", AMIType: "AL2023_x86_64_STANDARD", ReleaseVersion: "1.34.2-20261101"}}
	steps, _ := Build(s, nil)
	if !slices.Equal(titles(steps), []string{"Upgrade the control plane to 1.35", "Update the managed node groups"}) {
		t.Fatalf("titles: %q", titles(steps))
	}
	st := steps[1]
	if len(st.Items) != 1 || len(st.Notes) != 1 ||
		st.Items[0].Command != "aws eks update-nodegroup-version --region eu-west-1 --cluster-name prod --nodegroup-name ng --kubernetes-version 1.35" {
		t.Fatalf("step: %+v", st)
	}
}

func TestAutoMode(t *testing.T) {
	web := map[string]string{"app": "web"}
	s := snap()
	s.Nodes = []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{checks.ComputeTypeLabel: "auto"}}}}
	s.Deployments = []appsv1.Deployment{deployment("app", "web", ptr(int32(1)), web, nil)}
	s.PDBs = []policyv1.PodDisruptionBudget{{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "app"},
		Spec:       policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: web}},
		Status:     policyv1.PodDisruptionBudgetStatus{ExpectedPods: 1},
	}}
	steps, down := Build(s, nil)
	if !slices.Equal(titles(steps), []string{"Upgrade the control plane to 1.35", "EKS Auto Mode replaces its 1 node after step 1"}) {
		t.Fatalf("titles: %q", titles(steps))
	}
	if len(down) != 1 { // the PDB does not prevent the replacement
		t.Fatalf("downtime: %+v", down)
	}
}

func TestKarpenterStepAL2(t *testing.T) {
	s := snap()
	s.Karpenter = &cluster.Karpenter{NodeClasses: []cluster.EC2NodeClass{{Name: "old", AMITerms: []string{"al2@latest"}}}}
	steps, _ := Build(s, nil)
	if want := "Update amiSelectorTerms in EC2NodeClass old for 1.35; drift then replaces its nodes."; len(steps) != 2 || !slices.Equal(steps[1].Notes, []string{want}) {
		t.Fatalf("steps: %+v", steps)
	}
}
