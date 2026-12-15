// Package checks contains the upgrade readiness checks.
package checks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"k8s.io/apimachinery/pkg/util/version"

	"github.com/mstrugarevic1/eks-upgrade-check/pkg/aws"
	"github.com/mstrugarevic1/eks-upgrade-check/pkg/kube"
)

// ScanContext carries everything a check needs. Checks do not read flags or globals.
type ScanContext struct {
	KubeClient     *kube.Client
	AWSClient      *aws.Client // nil when Provider is not "eks" or the client could not be built
	AWSError       error       // why AWSClient is nil when Provider is "eks"
	CurrentVersion *version.Version
	TargetVersion  *version.Version
	Provider       string   // "" or "eks"
	Releases       Releases // available versions, loaded once per scan
	Logger         *slog.Logger
}

// CheckRunner is implemented by every check.
type CheckRunner interface {
	Name() string
	Title() string
	Category() string // "k8s" or "eks"
	Weight() int
	Run(ctx context.Context, sc *ScanContext) (*CheckResult, error)
}

// CheckResult is the outcome of one check.
type CheckResult struct {
	Name     string        `json:"name"`
	Title    string        `json:"title"`
	Category string        `json:"category"`
	Status   Status        `json:"status"`
	Weight   int           `json:"weight"`
	Message  string        `json:"message,omitempty"` // skip reason or error text
	Findings []Finding     `json:"findings"`
	Duration time.Duration `json:"duration_ns"`
}

// Status is the overall result of a check.
type Status int

const (
	StatusPass Status = iota
	StatusWarn
	StatusBlock
	StatusSkip  // check skipped (e.g. no EKS provider)
	StatusError // check failed to run
)

var statusNames = [...]string{"PASS", "WARN", "BLOCK", "SKIP", "ERROR"}

func (s Status) String() string { return statusNames[s] }

// MarshalText encodes the status as its name in JSON.
func (s Status) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// Severity ranks a single finding.
type Severity int

const (
	SeverityInfo Severity = iota
	SeverityLow
	SeverityMedium
	SeverityHigh
	SeverityBlock
)

var severityNames = [...]string{"INFO", "LOW", "MEDIUM", "HIGH", "BLOCK"}

func (s Severity) String() string { return severityNames[s] }

// MarshalText encodes the severity as its name in JSON.
func (s Severity) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// Finding is a single issue found by a check.
type Finding struct {
	Severity    Severity `json:"severity"`
	Resource    string   `json:"resource"`
	Namespace   string   `json:"namespace,omitempty"`
	Message     string   `json:"message"`
	Remediation string   `json:"remediation,omitempty"`
	Plan        bool     `json:"upgrade_plan,omitempty"` // INFO recommendation for the upgrade plan
}

// All returns every check in the order they are registered.
func All() []CheckRunner {
	return []CheckRunner{
		VersionCheck{meta{"version", "Kubernetes Version", "k8s", 15}, time.Now},
		TargetCheck{meta{"target", "Target Version", "k8s", 5}},
		APIsCheck{meta{"apis", "Deprecated APIs", "k8s", 20}},
		NodesCheck{meta{"nodes", "Node Readiness", "k8s", 15}},
		PDBCheck{meta{"pdb", "PDB Drain Blockers", "k8s", 10}},
		WorkloadsCheck{meta{"workloads", "Workload Health", "k8s", 10}, time.Now},
		WebhooksCheck{meta{"webhooks", "Webhooks", "k8s", 5}},
		InsightsCheck{meta{"insights", "EKS Upgrade Insights", "eks", 10}},
		AddonsCheck{meta{"addons", "EKS Add-on Compatibility", "eks", 10}},
		AMIsCheck{meta{"amis", "Node AMI Releases", "eks", 5}},
		SubnetsCheck{meta{"subnets", "Subnet Capacity", "eks", 5}},
		KarpenterCheck{meta{"karpenter", "Karpenter Compatibility", "eks", 5}},
		FargateCheck{meta{"fargate", "Fargate Profiles", "eks", 5}},
	}
}

// meta holds the static description shared by all checks.
type meta struct {
	name, title, category string
	weight                int
}

func (m meta) Name() string     { return m.name }
func (m meta) Title() string    { return m.title }
func (m meta) Category() string { return m.category }
func (m meta) Weight() int      { return m.weight }

// newResult derives the status from the findings: any BLOCK blocks,
// any LOW or higher warns, INFO alone passes.
func newResult(findings []Finding) *CheckResult {
	r := &CheckResult{Status: StatusPass, Findings: findings}
	for _, f := range findings {
		switch {
		case f.Severity == SeverityBlock:
			r.Status = StatusBlock
			return r
		case f.Severity > SeverityInfo:
			r.Status = StatusWarn
		}
	}
	return r
}

func skipped(reason string) *CheckResult {
	return &CheckResult{Status: StatusSkip, Message: reason}
}

// eksOnly returns a skip result when EKS checks are disabled, or an error when
// the AWS client is unavailable. It returns nil, nil when the check can run.
func eksOnly(sc *ScanContext) (*CheckResult, error) {
	if sc.Provider != "eks" {
		return skipped("requires --provider=eks"), nil
	}
	if sc.AWSClient == nil {
		if sc.AWSError != nil {
			return nil, sc.AWSError
		}
		return nil, errors.New("AWS client not configured")
	}
	return nil, nil
}

func minorVersions(n int) string {
	if n == 1 {
		return "1 minor version"
	}
	return fmt.Sprintf("%d minor versions", n)
}
