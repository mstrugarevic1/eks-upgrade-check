package engine

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/legacy/checks"
)

type stub struct {
	name   string
	weight int
	status checks.Status
	err    error
	panic  bool
}

func (s stub) Name() string     { return s.name }
func (s stub) Title() string    { return s.name }
func (s stub) Category() string { return "k8s" }
func (s stub) Weight() int      { return s.weight }
func (s stub) Run(context.Context, *checks.ScanContext) (*checks.CheckResult, error) {
	if s.panic {
		panic("boom")
	}
	return &checks.CheckResult{Status: s.status}, s.err
}

func TestRunScoreAndExitCode(t *testing.T) {
	sc := &checks.ScanContext{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	list := []checks.CheckRunner{
		stub{name: "version", weight: 50, status: checks.StatusPass},
		stub{name: "a", weight: 50, status: checks.StatusWarn},
		stub{name: "b", weight: 20, status: checks.StatusSkip},
		stub{name: "c", weight: 10, err: errors.New("fail")},
		stub{name: "d", weight: 10, panic: true},
	}
	res := Run(context.Background(), sc, list, Options{Workers: 2})

	if res[3].Status != checks.StatusError || res[4].Status != checks.StatusError {
		t.Fatalf("errors and panics must become ERROR: %+v %+v", res[3], res[4])
	}
	// (50 + 25) / (50 + 50 + 10 + 10) = 62.5
	if got := Score(res); got != 62 {
		t.Fatalf("score = %d, want 62", got)
	}
	r := &Report{Results: res}
	r.Finish()
	if r.Ready || r.ExitCode() != 3 {
		t.Fatalf("ready=%v exit=%d, want not ready and exit 3", r.Ready, r.ExitCode())
	}

	r.Results = append(r.Results, &checks.CheckResult{Status: checks.StatusBlock})
	if r.ExitCode() != 2 {
		t.Fatalf("exit = %d, want 2 with a BLOCK", r.ExitCode())
	}
	if ExitCode([]*Report{{Results: res[:2]}}) != 1 {
		t.Fatal("WARN only must exit 1")
	}
}
