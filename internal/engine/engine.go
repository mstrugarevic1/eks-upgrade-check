// Package engine runs checks and scores the results.
package engine

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/legacy/checks"
)

// wave1 checks run first and sequentially; all others run in parallel afterwards.
var wave1 = map[string]bool{"version": true, "target": true}

// Options control check execution.
type Options struct {
	Workers      int
	CheckTimeout time.Duration
}

// Report is the result of scanning one cluster.
type Report struct {
	Context        string                `json:"context"`
	Cluster        string                `json:"cluster"`
	Provider       string                `json:"provider,omitempty"`
	CurrentVersion string                `json:"current_version,omitempty"`
	TargetVersion  string                `json:"target_version,omitempty"`
	ScannedAt      time.Time             `json:"scanned_at"`
	Score          int                   `json:"score"`
	Ready          bool                  `json:"ready"`
	Error          string                `json:"error,omitempty"` // set when the cluster could not be scanned
	Results        []*checks.CheckResult `json:"results"`
}

// Run executes the checks and returns results in registration order.
func Run(ctx context.Context, sc *checks.ScanContext, list []checks.CheckRunner, opt Options) []*checks.CheckResult {
	results := make([]*checks.CheckResult, len(list))
	var rest []int
	for i, c := range list {
		if wave1[c.Name()] {
			results[i] = runOne(ctx, sc, c, opt.CheckTimeout)
		} else {
			rest = append(rest, i)
		}
	}

	jobs := make(chan int)
	var wg sync.WaitGroup
	for range max(opt.Workers, 1) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				results[i] = runOne(ctx, sc, list[i], opt.CheckTimeout)
			}
		}()
	}
	for _, i := range rest {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return results
}

// runOne runs a check with its own timeout. Errors and panics become StatusError.
func runOne(ctx context.Context, sc *checks.ScanContext, c checks.CheckRunner, timeout time.Duration) (res *checks.CheckResult) {
	start := time.Now()
	defer func() {
		if p := recover(); p != nil {
			res = &checks.CheckResult{Status: checks.StatusError, Message: fmt.Sprintf("panic: %v", p)}
		}
		res.Name, res.Title, res.Category, res.Weight = c.Name(), c.Title(), c.Category(), c.Weight()
		res.Duration = time.Since(start)
		slices.SortStableFunc(res.Findings, func(a, b checks.Finding) int {
			return cmp.Or(cmp.Compare(b.Severity, a.Severity), cmp.Compare(a.Resource, b.Resource))
		})
		sc.Logger.Debug("check done", "check", c.Name(), "status", res.Status, "duration", res.Duration)
	}()

	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	r, err := c.Run(ctx, sc)
	switch {
	case err != nil:
		return &checks.CheckResult{Status: checks.StatusError, Message: err.Error()}
	case r == nil:
		return &checks.CheckResult{Status: checks.StatusError, Message: "check returned no result"}
	}
	return r
}

// Score returns 0-100: PASS counts fully, WARN half, BLOCK and ERROR zero.
// SKIP checks are excluded from the total.
func Score(results []*checks.CheckResult) int {
	var total, got float64
	for _, r := range results {
		w := float64(r.Weight)
		switch r.Status {
		case checks.StatusSkip:
			continue
		case checks.StatusPass:
			got += w
		case checks.StatusWarn:
			got += w / 2
		}
		total += w
	}
	if total == 0 {
		return 100
	}
	return int(got / total * 100)
}

// Finish fills Score and Ready from the results.
func (r *Report) Finish() {
	if r.Error != "" {
		r.Score = 0
	} else {
		r.Score = Score(r.Results)
	}
	r.Ready = r.Error == "" && !hasStatus(r.Results, checks.StatusBlock) && !hasStatus(r.Results, checks.StatusError)
}

// ExitCode returns 2 for any BLOCK, 3 for scan or check errors, 1 for WARN, otherwise 0.
func (r *Report) ExitCode() int {
	switch {
	case r.Error != "":
		return 3
	case hasStatus(r.Results, checks.StatusBlock):
		return 2
	case hasStatus(r.Results, checks.StatusError):
		return 3
	case hasStatus(r.Results, checks.StatusWarn):
		return 1
	}
	return 0
}

// ExitCode returns the highest exit code across reports.
func ExitCode(reports []*Report) int {
	code := 0
	for _, r := range reports {
		code = max(code, r.ExitCode())
	}
	return code
}

// Count returns how many results have the given status.
func Count(results []*checks.CheckResult, s checks.Status) int {
	n := 0
	for _, r := range results {
		if r.Status == s {
			n++
		}
	}
	return n
}

func hasStatus(results []*checks.CheckResult, s checks.Status) bool {
	return Count(results, s) > 0
}
