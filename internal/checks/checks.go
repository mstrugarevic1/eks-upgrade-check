// Package checks evaluates a cluster.Snapshot. Checks are pure functions: they
// make no API calls and read the time only from Snapshot.ScannedAt.
package checks

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/aws/smithy-go"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

// Level ranks a finding.
type Level int

const (
	Warn Level = iota
	Block
)

func (l Level) String() string {
	if l == Block {
		return "BLOCK"
	}
	return "WARN"
}

// MarshalText encodes the level as its name in JSON.
func (l Level) MarshalText() ([]byte, error) { return []byte(l.String()), nil }

// Finding is one problem with one resource.
type Finding struct {
	Level     Level
	Kind      string // "PodDisruptionBudget"
	Namespace string
	Name      string
	Message   string
	Fix       string
	Docs      string // documentation link
	Details   []string
}

// Resource formats the resource as "Kind namespace/name", or "Kind name" for
// cluster-scoped objects.
func (f Finding) Resource() string {
	switch {
	case f.Namespace != "":
		return f.Kind + " " + f.Namespace + "/" + f.Name
	case f.Name != "":
		return f.Kind + " " + f.Name
	}
	return f.Kind
}

// Status is the outcome of one check.
type Status int

const (
	StatusOK Status = iota
	StatusWarn
	StatusBlock
	StatusNotChecked
	StatusNotUsed
)

var statusNames = [...]string{"OK", "WARN", "BLOCK", "NOT_CHECKED", "NOT_USED"}

func (s Status) String() string { return statusNames[s] }

// MarshalText encodes the status as its name in JSON.
func (s Status) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// Result is the outcome of one check. Summary describes what was seen when the
// status is OK, and counts the findings otherwise.
type Result struct {
	Check    string
	Status   Status
	Summary  string
	Findings []Finding
}

// Check is one readiness check and the Snapshot sources it needs.
type Check struct {
	Name  string
	Needs []cluster.Source
	Run   func(*cluster.Snapshot) Result
}

// All returns every check in report order.
func All() []Check {
	return []Check{
		versionCheck,
		statusCheck,
		insightsCheck,
		nodesCheck,
		pinningCheck,
		drainCheck,
		workloadsCheck,
		webhooksCheck,
		addonsCheck,
		amisCheck,
		karpenterCheck,
		subnetsCheck,
		eniCheck,
		fargateCheck,
	}
}

// Run runs every check. A check whose sources failed to collect is NOT CHECKED.
func Run(s *cluster.Snapshot) []Result {
	var results []Result
	for _, c := range All() {
		if err := s.Failed(c.Needs...); err != nil {
			results = append(results, Result{Check: c.Name, Status: StatusNotChecked, Summary: "not checked: " + Reason(err)})
			continue
		}
		r := c.Run(s)
		r.Check = c.Name
		finish(&r)
		results = append(results, r)
	}
	return results
}

// finish sorts the findings and derives status and summary from them.
func finish(r *Result) {
	slices.SortStableFunc(r.Findings, func(a, b Finding) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	blocks, warns := 0, 0
	for _, f := range r.Findings {
		if f.Level == Block {
			blocks++
		} else {
			warns++
		}
	}
	switch {
	case blocks > 0:
		r.Status, r.Summary = StatusBlock, Plural(blocks, "blocker")
		if warns > 0 {
			r.Summary += ", " + Plural(warns, "warning")
		}
	case warns > 0:
		r.Status, r.Summary = StatusWarn, Plural(warns, "warning")
	}
}

// Reason shortens a collection error to one line for the CHECKS section; the full
// error is in the -v log. AWS errors become the error code and the IAM action, such
// as "AccessDeniedException (servicequotas:GetServiceQuota)", and Kubernetes errors
// the status reason and the call, such as "Forbidden (list pods)". When AWS can't be
// used at all, the reason is shown once in the CLUSTER section.
func Reason(err error) string {
	var unavailable *cluster.AWSUnavailableError
	if errors.As(err, &unavailable) {
		return "no AWS access (see CLUSTER)"
	}
	var ce *cluster.CallError
	if errors.As(err, &ce) {
		var ae smithy.APIError
		if errors.As(err, &ae) {
			return ae.ErrorCode() + " (" + ce.Call + ")"
		}
		if reason := apierrors.ReasonForError(err); reason != metav1.StatusReasonUnknown {
			return string(reason) + " (" + ce.Call + ")"
		}
	}
	return cluster.OneLine(err.Error(), maxReason)
}

// maxReason is the longest reason shown in the CHECKS section.
const maxReason = 100

func ok(summary string) Result { return Result{Status: StatusOK, Summary: summary} }

func notUsed() Result { return Result{Status: StatusNotUsed, Summary: "not used"} }

// withFindings returns OK with summary, or the findings when there are any.
func withFindings(findings []Finding, summary string) Result {
	r := ok(summary)
	r.Findings = findings
	return r
}

// Plural formats a count with a noun: "1 blocker", "2 blockers".
func Plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}
