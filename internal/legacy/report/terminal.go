// Package report renders scan reports.
package report

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/fatih/color"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/engine"
	"github.com/mstrugarevic1/eks-upgrade-check/internal/legacy/checks"
)

const boxWidth = 58

var (
	bold     = color.New(color.Bold, color.FgHiWhite)
	red      = color.New(color.Bold, color.FgRed)
	yellow   = color.New(color.FgYellow)
	cyan     = color.New(color.FgCyan)
	dim      = color.New(color.Faint)
	green    = color.New(color.FgGreen)
	gray     = color.New(color.FgHiBlack)
	readyBG  = color.New(color.Bold, color.BgGreen, color.FgBlack)
	notReady = color.New(color.Bold, color.BgRed, color.FgWhite)
)

// statusOrder sorts the summary: most urgent first.
var statusOrder = map[checks.Status]int{checks.StatusBlock: 0, checks.StatusError: 1, checks.StatusWarn: 2, checks.StatusPass: 3, checks.StatusSkip: 4}

// Terminal writes the colored, human-readable report.
func Terminal(w io.Writer, reports []*engine.Report) {
	for i, r := range reports {
		if i > 0 {
			fmt.Fprintln(w)
		}
		terminalOne(w, r)
	}
}

func terminalOne(w io.Writer, r *engine.Report) {
	cluster := r.Cluster
	if r.Provider == "eks" {
		cluster += "  (EKS)"
	}
	head := []string{"eks-upgrade-check — Upgrade Readiness Report", "Context: " + r.Context, "Cluster: " + cluster}
	if r.CurrentVersion != "" {
		head = append(head, fmt.Sprintf("Current: %s  →  Target: %s", r.CurrentVersion, r.TargetVersion))
	}
	head = append(head, "Scanned: "+r.ScannedAt.UTC().Format("2006-01-02 15:04 UTC"))
	box(w, bold, head)
	fmt.Fprintln(w)

	if r.Error != "" {
		red.Fprintf(w, "  Scan failed: %s\n", r.Error)
		return
	}

	sorted := slices.Clone(r.Results)
	slices.SortStableFunc(sorted, func(a, b *checks.CheckResult) int { return statusOrder[a.Status] - statusOrder[b.Status] })

	for _, res := range sorted {
		icon, c := statusStyle(res.Status)
		note := res.Message
		if n := countNonInfo(res.Findings); n > 0 {
			note = plural(n, "finding")
		}
		fmt.Fprintf(w, "  %s %-38s %s\n", c.Sprintf("%s %-6s", icon, res.Status), res.Title, dim.Sprint(note))
	}

	for _, res := range sorted {
		if res.Status != checks.StatusBlock && res.Status != checks.StatusWarn && res.Status != checks.StatusError {
			continue
		}
		_, c := statusStyle(res.Status)
		title := fmt.Sprintf("── %s ── %s ", res.Title, res.Status)
		fmt.Fprintf(w, "\n%s\n", c.Sprint(title+strings.Repeat("─", max(0, boxWidth-utf8.RuneCountInString(title)))))
		if res.Status == checks.StatusError {
			fmt.Fprintf(w, "\n  %s\n", res.Message)
			continue
		}
		for _, f := range res.Findings {
			if f.Plan {
				continue
			}
			fmt.Fprintln(w)
			fmt.Fprintf(w, "  %s %s\n", severityColor(f.Severity).Sprintf("%-7s", f.Severity), f.Resource)
			if f.Namespace != "" {
				fmt.Fprintf(w, "          namespace: %s\n", f.Namespace)
			}
			fmt.Fprintf(w, "          %s\n", f.Message)
			if f.Remediation != "" {
				fmt.Fprintf(w, "          → %s\n", f.Remediation)
			}
		}
	}

	upgradePlan(w, sorted)

	fmt.Fprintln(w)
	verdict, vc := "READY", readyBG
	if !r.Ready {
		verdict, vc = "NOT READY", notReady
	}
	counts := fmt.Sprintf("%d BLOCK · %d WARN · %d PASS · %d SKIP · %d ERROR",
		engine.Count(r.Results, checks.StatusBlock), engine.Count(r.Results, checks.StatusWarn),
		engine.Count(r.Results, checks.StatusPass), engine.Count(r.Results, checks.StatusSkip),
		engine.Count(r.Results, checks.StatusError))
	fmt.Fprintf(w, "  Score: %d/100  %s\n  %s\n  %s\n", r.Score, vc.Sprintf(" %s ", verdict), counts, advice(r))
}

// upgradePlan lists the recommendations. They do not affect the score.
func upgradePlan(w io.Writer, results []*checks.CheckResult) {
	var plan []checks.Finding
	for _, res := range results {
		for _, f := range res.Findings {
			if f.Plan {
				plan = append(plan, f)
			}
		}
	}
	if len(plan) == 0 {
		return
	}
	title := "── Upgrade plan "
	fmt.Fprintf(w, "\n%s\n\n", bold.Sprint(title+strings.Repeat("─", boxWidth-utf8.RuneCountInString(title))))
	for _, f := range plan {
		fmt.Fprintf(w, "  %s\n", f.Resource)
		if f.Namespace != "" {
			fmt.Fprintf(w, "          namespace: %s\n", f.Namespace)
		}
		fmt.Fprintf(w, "          %s\n", f.Message)
		if f.Remediation != "" {
			fmt.Fprintf(w, "          → %s\n", f.Remediation)
		}
	}
}

func advice(r *engine.Report) string {
	switch {
	case engine.Count(r.Results, checks.StatusBlock) > 0:
		return "Resolve all BLOCK findings before upgrading."
	case engine.Count(r.Results, checks.StatusError) > 0:
		return "Some checks failed to run; readiness is unknown."
	case engine.Count(r.Results, checks.StatusWarn) > 0:
		return "Review WARN findings before upgrading."
	}
	return "No issues found."
}

func box(w io.Writer, c *color.Color, lines []string) {
	c.Fprintln(w, "╭"+strings.Repeat("─", boxWidth)+"╮")
	for _, l := range lines {
		pad := max(0, boxWidth-2-utf8.RuneCountInString(l))
		c.Fprintln(w, "│  "+l+strings.Repeat(" ", pad)+"│")
	}
	c.Fprintln(w, "╰"+strings.Repeat("─", boxWidth)+"╯")
}

func statusStyle(s checks.Status) (string, *color.Color) {
	switch s {
	case checks.StatusBlock:
		return "■", red
	case checks.StatusWarn:
		return "●", yellow
	case checks.StatusPass:
		return "✔", green
	case checks.StatusError:
		return "✖", red
	}
	return "○", gray
}

func severityColor(s checks.Severity) *color.Color {
	switch s {
	case checks.SeverityBlock:
		return red
	case checks.SeverityHigh:
		return yellow
	case checks.SeverityMedium:
		return cyan
	}
	return dim
}

func countNonInfo(fs []checks.Finding) int {
	n := 0
	for _, f := range fs {
		if f.Severity > checks.SeverityInfo {
			n++
		}
	}
	return n
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}
