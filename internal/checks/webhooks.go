package checks

import (
	"context"
	"fmt"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// WebhooksCheck finds fail-closed validating webhooks whose service has no ready endpoints.
// Such webhooks reject matching API requests, which can stall node drains and upgrades.
type WebhooksCheck struct{ meta }

func (WebhooksCheck) Run(ctx context.Context, sc *ScanContext) (*CheckResult, error) {
	cs := sc.KubeClient.Clientset
	cfgs, err := cs.AdmissionregistrationV1().ValidatingWebhookConfigurations().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list validatingwebhookconfigurations: %w", err)
	}
	var findings []Finding
	for _, cfg := range cfgs.Items {
		for _, w := range cfg.Webhooks {
			if w.FailurePolicy != nil && *w.FailurePolicy != admissionv1.Fail {
				continue
			}
			res := "ValidatingWebhookConfiguration/" + cfg.Name + " (" + w.Name + ")"
			svc := w.ClientConfig.Service
			if svc == nil {
				findings = append(findings, Finding{Severity: SeverityInfo, Resource: res, Message: "fail-closed webhook with an external URL"})
				continue
			}
			ready, err := readyEndpoints(ctx, sc, svc.Namespace, svc.Name)
			if err != nil {
				return nil, err
			}
			if ready == 0 {
				findings = append(findings, Finding{
					Severity:    SeverityHigh,
					Resource:    res,
					Message:     fmt.Sprintf("fail-closed webhook, service %s/%s has no ready endpoints", svc.Namespace, svc.Name),
					Remediation: "Fix the webhook backend or set failurePolicy: Ignore before the upgrade.",
				})
				continue
			}
			findings = append(findings, Finding{Severity: SeverityInfo, Resource: res, Message: fmt.Sprintf("fail-closed webhook, %d ready endpoints", ready)})
		}
	}
	return newResult(findings), nil
}

func readyEndpoints(ctx context.Context, sc *ScanContext, namespace, service string) (int, error) {
	slices, err := sc.KubeClient.Clientset.DiscoveryV1().EndpointSlices(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: discoveryv1.LabelServiceName + "=" + service,
	})
	if err != nil {
		return 0, fmt.Errorf("list endpointslices: %w", err)
	}
	n := 0
	for _, s := range slices.Items {
		for _, e := range s.Endpoints {
			if e.Conditions.Ready == nil || *e.Conditions.Ready {
				n++
			}
		}
	}
	return n, nil
}
