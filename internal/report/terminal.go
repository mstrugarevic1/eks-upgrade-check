package report

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/fatih/color"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/checks"
)

// fatih/color disables colors when NO_COLOR is set or stdout is not a terminal.
var (
	bold   = color.New(color.Bold)
	red    = color.New(color.FgRed, color.Bold)
	yellow = color.New(color.FgYellow)
	cyan   = color.New(color.FgCyan)
	green  = color.New(color.FgGreen)
	gray   = color.New(color.FgHiBlack)
)

const (
	factWidth  = 16 // CLUSTER labels
	checkWidth = 22 // CHECKS names
	lineWidth  = 80 // wrap for the add-on list
	fixWidth   = 90 // wrap for the fix text
)

// Terminal writes the human-readable report.
func Terminal(w io.Writer, r *Report) {
	head := []string{"eks-upgrade-check"}
	if r.Cluster.Name != "" {
		head = append(head, r.Cluster.Name, r.Cluster.Region)
	}
	head = append(head, "context "+r.Context, r.ScannedAt.UTC().Format("2006-01-02 15:04 UTC"))
	bold.Fprintln(w, strings.Join(head, " · "))

	section(w, "CLUSTER")
	clusterSection(w, r.Cluster)

	if r.Result == UpToDate {
		fmt.Fprintf(w, "\nAlready on the latest EKS version (%s). Nothing to upgrade.\n", r.Cluster.CurrentVersion)
		return
	}

	section(w, "CHECKS")
	for _, c := range r.Checks {
		icon, col := statusIcon(c.Status)
		fmt.Fprintf(w, "  %s  %-*s%s\n", col.Sprint(icon), checkWidth, c.Name, c.Summary)
	}

	findings(w, r, checks.Block, "BLOCKERS", "✗", red)
	findings(w, r, checks.Warn, "WARNINGS", "!", yellow)

	if len(r.Steps) > 0 {
		section(w, "UPGRADE STEPS")
		for i, st := range r.Steps {
			end := "."
			if len(st.Items) > 0 || len(st.Notes) > 0 {
				end = ":"
			}
			fmt.Fprintf(w, "  %d. %s%s\n", i+1, st.Title, end)
			width := 0
			for _, it := range st.Items {
				width = max(width, utf8.RuneCountInString(it.Name))
			}
			for _, it := range st.Items {
				if it.Name == "" {
					fmt.Fprintf(w, "       %s\n", it.Command)
					continue
				}
				fmt.Fprintf(w, "       %-*s  %s → %s\n", width, it.Name, it.From, it.To)
				if it.Command != "" {
					fmt.Fprintf(w, "         %s\n", it.Command)
				}
			}
			for _, n := range st.Notes {
				fmt.Fprintf(w, "     %s\n", n)
			}
		}
	}

	if len(r.Downtime) > 0 {
		section(w, "DOWNTIME WHILE NODES ROTATE")
		width := 0
		for _, d := range r.Downtime {
			width = max(width, utf8.RuneCountInString(d.Resource))
		}
		for _, d := range r.Downtime {
			fmt.Fprintf(w, "  %-*s   %s\n", width, d.Resource, d.Reason)
		}
	}

	counts := []string{checks.Plural(r.Count(checks.Block), "blocker"), checks.Plural(r.Count(checks.Warn), "warning")}
	if n := r.NotChecked(); n > 0 {
		counts = append(counts, fmt.Sprintf("%d not checked", n))
	}
	fmt.Fprintf(w, "\n%s  %s · %s    exit code %d\n", bold.Sprint("RESULT"), resultColor(r.Result).Sprint(strings.ReplaceAll(r.Result, "_", " ")), strings.Join(counts, " · "), r.ExitCode)
}

func section(w io.Writer, title string) {
	fmt.Fprintln(w)
	bold.Fprintln(w, title)
}

func fact(w io.Writer, label string, lines ...string) {
	for i, l := range lines {
		if i == 0 {
			fmt.Fprintf(w, "  %-*s%s\n", factWidth, label, l)
		} else {
			fmt.Fprintf(w, "  %-*s%s\n", factWidth, "", l)
		}
	}
}

func clusterSection(w io.Writer, c Cluster) {
	switch {
	case c.AWSIdentity != nil:
		fact(w, "AWS identity", c.AWSIdentity.ARN)
	case c.AWSError != "":
		fact(w, "AWS", "not available: "+c.AWSError)
	}
	v := c.CurrentVersion
	if c.TargetVersion != "" {
		v += " → " + c.TargetVersion
	}
	if c.LatestVersion != "" {
		v += " (latest on EKS: " + c.LatestVersion + ")"
	}
	fact(w, "Version", v)

	if s := c.Support; s != nil {
		switch s.Status {
		case "EXTENDED":
			fact(w, "Support", fmt.Sprintf("extended since %s, ends %s (extra cost)", s.StandardSupportEnd, s.ExtendedSupportEnd))
		case "UNSUPPORTED":
			fact(w, "Support", "extended support ended "+s.ExtendedSupportEnd)
		default:
			fact(w, "Support", "standard until "+s.StandardSupportEnd)
		}
	}
	if c.UpgradePolicy != "" {
		fact(w, "Upgrade policy", c.UpgradePolicy)
	}

	if c.NodeGroups != nil {
		lines := []string{"none"}
		if len(c.NodeGroups) > 0 {
			lines = nil
			width := 0
			for _, g := range c.NodeGroups {
				width = max(width, utf8.RuneCountInString(g.Name))
			}
			for _, g := range c.NodeGroups {
				l := fmt.Sprintf("%-*s  %s  %s %s", width, g.Name, checks.Plural(g.Nodes, "node"), g.AMIType, g.ReleaseVersion)
				if g.AvailabilityZones > 0 {
					l += fmt.Sprintf("  %d AZs", g.AvailabilityZones)
				}
				lines = append(lines, l)
			}
		}
		fact(w, "Node groups", lines...)
	}

	if k := c.Karpenter; k != nil {
		if !k.Installed {
			fact(w, "Karpenter", "not installed")
		} else {
			parts := []string{k.Version}
			if len(k.NodePools) > 0 {
				parts = append(parts, "NodePool "+strings.Join(k.NodePools, ", "))
			}
			if len(k.EC2NodeClasses) > 0 {
				var ncs []string
				for _, name := range k.EC2NodeClasses {
					ncs = append(ncs, fmt.Sprintf("%s (%s)", name, strings.Join(k.AMISelectors[name], ", ")))
				}
				parts = append(parts, "EC2NodeClass "+strings.Join(ncs, ", "))
			}
			fact(w, "Karpenter", strings.Join(parts, " · "))
		}
	}

	if c.SelfManagedNodes != nil && c.FargatePods != nil {
		fact(w, "Other nodes", fmt.Sprintf("%d self-managed · %d on Fargate", *c.SelfManagedNodes, *c.FargatePods))
	}

	if c.Addons != nil {
		var items []string
		for _, a := range c.Addons {
			item := a.Name + " " + a.Version
			if !a.Managed {
				item += " (self-managed)"
			}
			items = append(items, item)
		}
		if len(items) == 0 {
			items = []string{"none"}
		}
		fact(w, "Add-ons", wrap(items, " · ", lineWidth-2-factWidth)...)
	}

	if c.InsightsRefreshedAt != nil {
		fact(w, "Insights", "last refreshed "+c.InsightsRefreshedAt.Format("2006-01-02 15:04 UTC"))
	}
}

// wrap joins items with sep into lines of at most width runes; an item is never split.
func wrap(items []string, sep string, width int) []string {
	var lines []string
	cur := ""
	for _, it := range items {
		switch {
		case cur == "":
			cur = it
		case utf8.RuneCountInString(cur+sep+it) <= width:
			cur += sep + it
		default:
			lines = append(lines, cur)
			cur = it
		}
	}
	return append(lines, cur)
}

func findings(w io.Writer, r *Report, level checks.Level, title, icon string, col *color.Color) {
	n := r.Count(level)
	if n == 0 {
		return
	}
	section(w, fmt.Sprintf("%s (%d)", title, n))
	first := true
	for _, f := range r.Findings {
		if f.Level != level {
			continue
		}
		if !first {
			fmt.Fprintln(w)
		}
		first = false
		fmt.Fprintf(w, "  %s %s\n", col.Sprint(icon), f.Resource)
		if f.Message != "" {
			fmt.Fprintf(w, "    %s\n", f.Message)
		}
		for _, d := range f.Details {
			fmt.Fprintf(w, "      %s\n", d)
		}
		if f.Fix != "" {
			for i, l := range wrap(strings.Fields(f.Fix), " ", fixWidth) {
				if i == 0 {
					fmt.Fprintf(w, "    → %s\n", l)
				} else {
					fmt.Fprintf(w, "      %s\n", l)
				}
			}
		}
		if f.Docs != "" {
			fmt.Fprintf(w, "      Docs: %s\n", f.Docs)
		}
	}
}

func statusIcon(s checks.Status) (string, *color.Color) {
	switch s {
	case checks.StatusOK:
		return "✓", green
	case checks.StatusWarn:
		return "!", yellow
	case checks.StatusBlock:
		return "✗", red
	case checks.StatusNotChecked:
		return "?", cyan
	}
	return "–", gray
}

func resultColor(result string) *color.Color {
	switch result {
	case NotReady:
		return red
	case Incomplete:
		return cyan
	case ReadyWithWarnings:
		return yellow
	}
	return green
}
