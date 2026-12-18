package checks

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/discovery"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/catalog"
)

const lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// APIsCheck finds deprecated and removed APIs in two places:
// the apiserver metric apiserver_requested_deprecated_apis (clients still calling them)
// and the last-applied-configuration annotation of live objects (manifests still using them).
type APIsCheck struct{ meta }

func (APIsCheck) Run(ctx context.Context, sc *ScanContext) (*CheckResult, error) {
	findings := deprecatedAPIRequests(ctx, sc)

	annFindings, err := lastAppliedAPIs(ctx, sc)
	if err != nil {
		return nil, err
	}
	return newResult(append(findings, annFindings...)), nil
}

var labelRe = regexp.MustCompile(`(\w+)="([^"]*)"`)

// deprecatedAPIRequests reads /metrics. The metric resets when the apiserver
// restarts and covers only the apiserver instance that answers the request.
func deprecatedAPIRequests(ctx context.Context, sc *ScanContext) []Finding {
	body, err := sc.KubeClient.RawGet(ctx, "/metrics")
	if err != nil {
		return []Finding{{
			Severity: SeverityInfo,
			Resource: "/metrics",
			Message:  "could not read apiserver metrics, only manifests were checked: " + err.Error(),
		}}
	}
	var findings []Finding
	for _, line := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(line, "apiserver_requested_deprecated_apis{") {
			continue
		}
		labels := map[string]string{}
		for _, m := range labelRe.FindAllStringSubmatch(line, -1) {
			labels[m[1]] = m[2]
		}
		gv := labels["version"]
		if labels["group"] != "" {
			gv = labels["group"] + "/" + gv
		}
		f := Finding{
			Severity: SeverityLow,
			Resource: gv + " " + labels["resource"],
			Message:  "deprecated API is still being requested by clients",
		}
		if removed := labels["removed_release"]; removed != "" {
			f.Message += ", removed in " + removed
			if v, err := version.ParseMajorMinor(removed); err == nil && !v.GreaterThan(sc.TargetVersion) {
				f.Severity = SeverityBlock
				f.Remediation = "Update the clients (controllers, CI jobs, Helm charts) calling this API before upgrading."
			}
		}
		findings = append(findings, f)
	}
	return findings
}

// lastAppliedAPIs lists objects of every catalog resource still served by the
// cluster and checks the apiVersion recorded by kubectl apply.
func lastAppliedAPIs(ctx context.Context, sc *ScanContext) ([]Finding, error) {
	served, err := servedVersions(sc)
	if err != nil {
		return nil, err
	}

	byGroupResource := map[schema.GroupResource][]catalog.API{}
	for _, a := range catalog.Default.APIs {
		gr := schema.GroupResource{Group: a.Group, Resource: a.Resource}
		byGroupResource[gr] = append(byGroupResource[gr], a)
	}

	var findings []Finding
	for gr, apis := range byGroupResource {
		v, ok := served[gr]
		if !ok {
			continue
		}
		list, err := sc.KubeClient.Metadata.Resource(gr.WithVersion(v)).List(ctx, metav1.ListOptions{})
		if err != nil {
			sc.Logger.Debug("list failed", "resource", gr.String(), "error", err)
			continue
		}
		for _, obj := range list.Items {
			ann := obj.Annotations[lastAppliedAnnotation]
			if ann == "" {
				continue
			}
			var applied struct {
				APIVersion string `json:"apiVersion"`
			}
			if json.Unmarshal([]byte(ann), &applied) != nil {
				continue
			}
			for _, a := range apis {
				if a.GroupVersion() == applied.APIVersion {
					findings = append(findings, apiFinding(a, obj.Namespace, obj.Name, sc))
				}
			}
		}
	}
	return findings, nil
}

func apiFinding(a catalog.API, namespace, name string, sc *ScanContext) Finding {
	removed := version.MustParseMajorMinor(a.RemovedIn)
	f := Finding{
		Resource:    fmt.Sprintf("%s %s/%s", a.GroupVersion(), a.Kind, name),
		Namespace:   namespace,
		Remediation: "Use " + a.Replacement + " in the source manifest.",
	}
	switch {
	case removed.GreaterThan(sc.TargetVersion):
		f.Severity = SeverityLow
		f.Message = fmt.Sprintf("last applied with an API deprecated in %s, removed in %s", a.DeprecatedIn, a.RemovedIn)
	case removed.GreaterThan(sc.CurrentVersion):
		f.Severity = SeverityBlock
		f.Message = fmt.Sprintf("last applied with an API removed in %s; re-applying this manifest fails after the upgrade", a.RemovedIn)
	default:
		f.Severity = SeverityHigh
		f.Message = fmt.Sprintf("last applied with an API already removed in %s; re-applying this manifest fails", a.RemovedIn)
	}
	return f
}

// servedVersions maps each group/resource to the version the cluster prefers.
// Partial discovery failures (e.g. an unavailable aggregated API) are tolerated.
func servedVersions(sc *ScanContext) (map[schema.GroupResource]string, error) {
	lists, err := discovery.ServerPreferredResources(sc.KubeClient.Clientset.Discovery())
	if err != nil && !discovery.IsGroupDiscoveryFailedError(err) {
		return nil, fmt.Errorf("discovery: %w", err)
	}
	served := map[schema.GroupResource]string{}
	for _, l := range lists {
		gv, err := schema.ParseGroupVersion(l.GroupVersion)
		if err != nil {
			continue
		}
		for _, r := range l.APIResources {
			served[schema.GroupResource{Group: gv.Group, Resource: r.Name}] = gv.Version
		}
	}
	return served, nil
}
