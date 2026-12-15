package checks

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// pendingGrace ignores pods that are only briefly Pending.
const pendingGrace = 5 * time.Minute

// WorkloadsCheck finds unavailable deployments, crashlooping and long-pending pods.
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
