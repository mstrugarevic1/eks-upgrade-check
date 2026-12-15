package checks

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PDBCheck finds PodDisruptionBudgets that currently allow no disruptions,
// which blocks node drains during the upgrade.
type PDBCheck struct{ meta }

func (PDBCheck) Run(ctx context.Context, sc *ScanContext) (*CheckResult, error) {
	pdbs, err := sc.KubeClient.Clientset.PolicyV1().PodDisruptionBudgets("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list poddisruptionbudgets: %w", err)
	}
	var findings []Finding
	for _, p := range pdbs.Items {
		if p.Status.ExpectedPods == 0 || p.Status.DisruptionsAllowed > 0 {
			continue
		}
		rule := "PDB"
		switch {
		case p.Spec.MinAvailable != nil:
			rule = "minAvailable=" + p.Spec.MinAvailable.String()
		case p.Spec.MaxUnavailable != nil:
			rule = "maxUnavailable=" + p.Spec.MaxUnavailable.String()
		}
		findings = append(findings, Finding{
			Severity:    SeverityBlock,
			Resource:    "PodDisruptionBudget/" + p.Name,
			Namespace:   p.Namespace,
			Message:     fmt.Sprintf("%s with %d healthy of %d expected pods allows 0 disruptions", rule, p.Status.CurrentHealthy, p.Status.ExpectedPods),
			Remediation: "Relax the PDB or add replicas before the upgrade.",
		})
	}
	return newResult(findings), nil
}
