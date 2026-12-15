package checks

import (
	"context"
	"fmt"
	"strings"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// WebhooksCheck finds fail-closed validating and mutating webhooks whose service has
// no ready endpoints. Such webhooks reject matching API requests, which can stall node
// drains and upgrades.
type WebhooksCheck struct{ meta }

func (WebhooksCheck) Run(ctx context.Context, sc *ScanContext) (*CheckResult, error) {
	admission := sc.KubeClient.Clientset.AdmissionregistrationV1()
	validating, err := admission.ValidatingWebhookConfigurations().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list validatingwebhookconfigurations: %w", err)
	}
	mutating, err := admission.MutatingWebhookConfigurations().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list mutatingwebhookconfigurations: %w", err)
	}

	var findings []Finding
	for _, cfg := range validating.Items {
		for _, w := range cfg.Webhooks {
			f, err := checkWebhook(ctx, sc, "Validating", cfg.Name, w.Name, w.FailurePolicy, w.ClientConfig)
			if err != nil {
				return nil, err
			}
			findings = append(findings, f...)
		}
	}
	for _, cfg := range mutating.Items {
		for _, w := range cfg.Webhooks {
			f, err := checkWebhook(ctx, sc, "Mutating", cfg.Name, w.Name, w.FailurePolicy, w.ClientConfig)
			if err != nil {
				return nil, err
			}
			findings = append(findings, f...)
		}
	}
	return newResult(findings), nil
}

// checkWebhook reports one webhook of kind "Validating" or "Mutating".
// Webhooks with failurePolicy Ignore produce no finding.
func checkWebhook(ctx context.Context, sc *ScanContext, kind, cfgName, name string, policy *admissionv1.FailurePolicyType, cc admissionv1.WebhookClientConfig) ([]Finding, error) {
	if policy != nil && *policy != admissionv1.Fail {
		return nil, nil
	}
	res := kind + "WebhookConfiguration/" + cfgName + " (" + name + ")"
	label := "fail-closed " + strings.ToLower(kind) + " webhook"
	if cc.Service == nil {
		return []Finding{{Severity: SeverityInfo, Resource: res, Message: label + " with an external URL"}}, nil
	}
	svc := cc.Service
	ready, err := readyEndpoints(ctx, sc, svc.Namespace, svc.Name)
	if err != nil {
		return nil, err
	}
	if ready == 0 {
		return []Finding{{
			Severity:    SeverityHigh,
			Resource:    res,
			Message:     fmt.Sprintf("%s, service %s/%s has no ready endpoints", label, svc.Namespace, svc.Name),
			Remediation: "Fix the webhook backend or set failurePolicy: Ignore before the upgrade.",
		}}, nil
	}
	return []Finding{{Severity: SeverityInfo, Resource: res, Message: fmt.Sprintf("%s, %d ready endpoints", label, ready)}}, nil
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
