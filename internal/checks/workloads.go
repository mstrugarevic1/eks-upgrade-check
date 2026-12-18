package checks

import (
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

const (
	// pendingGrace ignores pods that are only briefly Pending.
	pendingGrace = 5 * time.Minute
	// stuckAfter is how long an object may stay Terminating before it is reported.
	stuckAfter = 30 * time.Minute
)

var workloadsCheck = Check{
	Name:  "Workload health",
	Needs: []cluster.Source{cluster.SourceDeployments, cluster.SourcePods, cluster.SourceNamespaces},
	Run:   checkWorkloads,
}

// checkWorkloads finds unavailable deployments, crashlooping and long-pending pods,
// and namespaces and pods stuck in Terminating.
func checkWorkloads(s *cluster.Snapshot) Result {
	now := s.ScannedAt
	var findings []Finding
	for _, d := range s.Deployments {
		if d.Spec.Replicas != nil && *d.Spec.Replicas > 0 && d.Status.AvailableReplicas == 0 {
			findings = append(findings, Finding{
				Level:     Warn,
				Kind:      "Deployment",
				Namespace: d.Namespace,
				Name:      d.Name,
				Message:   fmt.Sprintf("0 of %d replicas available", *d.Spec.Replicas),
				Fix:       "Fix the deployment before the upgrade so new issues are not hidden.",
			})
		}
	}
	for _, p := range s.Pods {
		pod := Finding{Level: Warn, Kind: "Pod", Namespace: p.Namespace, Name: p.Name}
		if crashLooping(p) {
			f := pod
			f.Message, f.Fix = "container in CrashLoopBackOff", "Check the pod logs and fix the crash before the upgrade."
			findings = append(findings, f)
		}
		if p.DeletionTimestamp != nil {
			if age := now.Sub(p.DeletionTimestamp.Time); age > stuckAfter {
				f := pod
				f.Message = "Terminating for " + age.Round(time.Minute).String()
				if p.Spec.NodeName != "" {
					f.Message += " on node " + p.Spec.NodeName
				}
				if len(p.Finalizers) > 0 {
					f.Message += "; finalizers: " + strings.Join(p.Finalizers, ", ")
				}
				f.Fix = "Check the node and the controller that owns the finalizers; stuck pods also stall drains."
				findings = append(findings, f)
			}
			continue
		}
		if p.Status.Phase == corev1.PodPending && now.Sub(p.CreationTimestamp.Time) > pendingGrace {
			f := pod
			f.Message = "pod Pending for " + now.Sub(p.CreationTimestamp.Time).Round(time.Minute).String()
			f.Fix = "Check scheduling events; drained pods may also fail to schedule."
			findings = append(findings, f)
		}
	}
	for _, ns := range s.Namespaces {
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
			Level:   Warn,
			Kind:    "Namespace",
			Name:    ns.Name,
			Message: msg,
			Fix:     "Find what holds it (finalizers on remaining resources, an unavailable API service) and fix the controller.",
		})
	}
	return withFindings(findings, "no unavailable, crashlooping, pending or stuck workloads")
}

func crashLooping(p corev1.Pod) bool {
	for _, s := range append(p.Status.InitContainerStatuses, p.Status.ContainerStatuses...) {
		if s.State.Waiting != nil && s.State.Waiting.Reason == "CrashLoopBackOff" {
			return true
		}
	}
	return false
}
