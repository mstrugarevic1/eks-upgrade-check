package report

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/engine"
	"github.com/mstrugarevic1/eks-upgrade-check/internal/legacy/checks"
)

func sampleReports() []*engine.Report {
	r := &engine.Report{
		Context: "prod", Cluster: "prod-eu", Provider: "eks", CurrentVersion: "1.29", TargetVersion: "1.30",
		ScannedAt: time.Date(2026, 12, 15, 14, 32, 0, 0, time.UTC),
		Results: []*checks.CheckResult{
			{Name: "pdb", Title: "PDB Drain Blockers", Status: checks.StatusBlock, Weight: 10, Findings: []checks.Finding{
				{Severity: checks.SeverityBlock, Resource: "PodDisruptionBudget/<redis>", Namespace: "cache", Message: "allows 0 disruptions", Remediation: "Relax the PDB."},
			}},
			{Name: "target", Title: "Target Version", Status: checks.StatusPass, Weight: 5},
			{Name: "addons", Title: "EKS Add-on Compatibility", Status: checks.StatusPass, Weight: 10, Findings: []checks.Finding{
				{Severity: checks.SeverityInfo, Resource: "Add-on vpc-cni", Message: "v1.18.3-eksbuild.1 → v1.19.2-eksbuild.1 (default for 1.30)", Plan: true},
				{Severity: checks.SeverityInfo, Resource: "Deployment/admin-ui", Namespace: "shop", Message: "1 replica", Plan: true},
			}},
			{Name: "fargate", Title: "Fargate Profiles", Status: checks.StatusSkip, Message: "no Fargate profiles found"},
		},
	}
	r.Finish()
	return []*engine.Report{r, {Context: "broken", Error: "connect to cluster: refused"}}
}

func TestTerminal(t *testing.T) {
	var b bytes.Buffer
	Terminal(&b, sampleReports())
	for _, want := range []string{"PDB Drain Blockers", "NOT READY", "Relax the PDB.", "Scan failed: connect to cluster: refused", "Upgrade plan", "v1.19.2-eksbuild.1 (default for 1.30)", "Deployment/admin-ui\n          namespace: shop\n          1 replica"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("terminal output missing %q", want)
		}
	}
}

func TestJSON(t *testing.T) {
	var b bytes.Buffer
	if err := JSON(&b, sampleReports()); err != nil {
		t.Fatal(err)
	}
	var out struct {
		Reports []struct {
			Results []struct {
				Status string `json:"status"`
			} `json:"results"`
		} `json:"reports"`
	}
	if err := json.Unmarshal(b.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Reports[0].Results[0].Status != "BLOCK" {
		t.Fatalf("status not encoded as name: %s", b.String())
	}
}

func TestHTMLEscapes(t *testing.T) {
	var b bytes.Buffer
	if err := HTML(&b, sampleReports()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "<redis>") || !strings.Contains(b.String(), "&lt;redis&gt;") {
		t.Fatal("resource names must be HTML-escaped")
	}
}
