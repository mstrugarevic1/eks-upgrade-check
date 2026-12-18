package checks

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/version"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	metafake "k8s.io/client-go/metadata/fake"

	"github.com/mstrugarevic1/eks-upgrade-check/pkg/kube"
)

// newSC builds a ScanContext for 1.29 -> 1.30 backed by fake clients.
func newSC(objs ...runtime.Object) *ScanContext {
	scheme := metafake.NewTestScheme()
	_ = metav1.AddMetaToScheme(scheme)
	return &ScanContext{
		KubeClient: &kube.Client{
			Clientset: kubefake.NewClientset(objs...),
			Metadata:  metafake.NewSimpleMetadataClient(scheme),
			Dynamic:   newDynamic(),
			RawGet: func(context.Context, string) ([]byte, error) {
				return nil, errors.New("metrics not available in test")
			},
		},
		CurrentVersion: version.MustParseMajorMinor("1.29"),
		TargetVersion:  version.MustParseMajorMinor("1.30"),
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// newDynamic returns a fake dynamic client that knows the Karpenter list kinds.
func newDynamic(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{ec2NodeClassGVR: "EC2NodeClassList", nodePoolGVR: "NodePoolList"}, objs...)
}

func run(t *testing.T, c CheckRunner, sc *ScanContext) *CheckResult {
	t.Helper()
	r, err := c.Run(context.Background(), sc)
	if err != nil {
		t.Fatalf("%s: unexpected error: %v", c.Name(), err)
	}
	return r
}

func wantStatus(t *testing.T, r *CheckResult, want Status) {
	t.Helper()
	if r.Status != want {
		t.Fatalf("status = %s, want %s; findings: %+v", r.Status, want, r.Findings)
	}
}

func ptr[T any](v T) *T { return &v }
