package checks

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// pendingGrace ignores pods that are only briefly Pending.
	pendingGrace = 5 * time.Minute
	// stuckAfter is how long an object may stay Terminating before it is reported.
	stuckAfter = 30 * time.Minute
)

// WorkloadsCheck finds unavailable deployments, crashlooping and long-pending pods,
// and namespaces and pods stuck in Terminating.
type WorkloadsCheck struct {
	meta
	now func() time.Time
}

func (c WorkloadsCheck) Run(ctx context.Context, sc *ScanContext) (*CheckResult, error) {
	cs := sc.KubeClient.Clientset
	deps, err := cs.AppsV1().Deployments("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list deployments: %w", err)
	}
	pods, err := cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}

	var findings []Finding
	for _, d := range deps.Items {
		if d.Spec.Replicas != nil && *d.Spec.Replicas > 0 && d.Status.AvailableReplicas == 0 {
			findings = append(findings, Finding{
				Severity:    SeverityHigh,
				Resource:    "Deployment/" + d.Name,
				Namespace:   d.Namespace,
				Message:     fmt.Sprintf("0 of %d replicas available", *d.Spec.Replicas),
				Remediation: "Fix the deployment before the upgrade so new issues are not hidden.",
			})
		}
	}
	now := c.now()
	for _, p := range pods.Items {
		if crashLooping(p) {
			findings = append(findings, Finding{
				Severity:    SeverityMedium,
				Resource:    "Pod/" + p.Name,
				Namespace:   p.Namespace,
				Message:     "container in CrashLoopBackOff",
				Remediation: "Check the pod logs and fix the crash before the upgrade.",
			})
		}
		if p.DeletionTimestamp != nil {
			if age := now.Sub(p.DeletionTimestamp.Time); age > stuckAfter {
				msg := "Terminating for " + age.Round(time.Minute).String()
				if p.Spec.NodeName != "" {
					msg += " on node " + p.Spec.NodeName
				}
				if len(p.Finalizers) > 0 {
					msg += "; finalizers: " + strings.Join(p.Finalizers, ", ")
				}
				findings = append(findings, Finding{
					Severity:    SeverityMedium,
					Resource:    "Pod/" + p.Name,
					Namespace:   p.Namespace,
					Message:     msg,
					Remediation: "Check the node and the controller that owns the finalizers; stuck pods also stall drains.",
				})
			}
			continue
		}
		if p.Status.Phase == corev1.PodPending && now.Sub(p.CreationTimestamp.Time) > pendingGrace {
			findings = append(findings, Finding{
				Severity:    SeverityMedium,
				Resource:    "Pod/" + p.Name,
				Namespace:   p.Namespace,
				Message:     "pod Pending for " + now.Sub(p.CreationTimestamp.Time).Round(time.Minute).String(),
				Remediation: "Check scheduling events; drained pods may also fail to schedule.",
			})
		}
	}
	nss, err := cs.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list namespaces: %w", err)
	}
	for _, ns := range nss.Items {
		if ns.DeletionTimestamp == nil || now.Sub(ns.DeletionTimestamp.Time) <= stuckAfter {
			continue
		}
		msg := "Terminating for " + now.Sub(ns.DeletionTimestamp.Time).Round(time.Minute).String()
		for _, c := range ns.Status.Conditions {
			if c.Status == corev1.ConditionTrue && c.Message != "" {
				msg += "; " + c.Message
			}
		}
		findings = append(findings, Finding{
			Severity:    SeverityMedium,
			Resource:    "Namespace/" + ns.Name,
			Message:     msg,
			Remediation: "Find what holds it (finalizers on remaining resources, an unavailable API service) and fix the controller.",
		})
	}
	return newResult(findings), nil
}

func crashLooping(p corev1.Pod) bool {
	for _, s := range append(p.Status.InitContainerStatuses, p.Status.ContainerStatuses...) {
		if s.State.Waiting != nil && s.State.Waiting.Reason == "CrashLoopBackOff" {
			return true
		}
	}
	return false
}
