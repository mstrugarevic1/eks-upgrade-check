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
				Fix:       "Check it with kubectl describe deployment and the events of its pods. Fix it, or scale it to 0 if it is not used, so problems caused by the upgrade are easy to tell apart.",
				Docs:      docsDebugPods,
			})
		}
	}
	for _, p := range s.Pods {
		pod := Finding{Level: Warn, Kind: "Pod", Namespace: p.Namespace, Name: p.Name}
		if crashLooping(p) {
			f := pod
			f.Message, f.Docs = "container in CrashLoopBackOff", docsDebugPods
			f.Fix = "Read the logs of the crashed container with kubectl logs --previous and fix the crash before the upgrade. A crashing pod can also keep a PDB at 0 allowed disruptions."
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
				f.Fix, f.Docs = "Check that the node is running and that the controller that owns the finalizers works; stuck pods also stall drains. Force-delete the pod only when you are sure it no longer runs.", docsFinalizers
				findings = append(findings, f)
			}
			continue
		}
		if p.Status.Phase == corev1.PodPending && now.Sub(p.CreationTimestamp.Time) > pendingGrace {
			f := pod
			f.Message = "pod Pending for " + now.Sub(p.CreationTimestamp.Time).Round(time.Minute).String()
			f.Fix, f.Docs = "Read the events with kubectl describe pod. Common causes are too little free CPU or memory, node selectors, taints and unbound volumes. Drained pods can fail to schedule for the same reason.", docsDebugPods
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
			Fix:     "Look for remaining resources with finalizers, and for an unavailable API service with kubectl get apiservices. Fix the controller that removes the finalizers. Removing them by hand can leave resources behind, such as load balancers.",
			Docs:    docsFinalizers,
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
