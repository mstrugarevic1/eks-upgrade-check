package checks

import (
	"fmt"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

// maxInsightResources is how many non-passing resources are listed per insight.
const maxInsightResources = 5

var insightsCheck = Check{
	Name:  "Upgrade Insights",
	Needs: []cluster.Source{cluster.SourceInsights},
	Run:   checkInsights,
}

func checkInsights(s *cluster.Snapshot) Result {
	if len(s.Insights) == 0 {
		return withFindings([]Finding{{
			Level:   Warn,
			Kind:    "Upgrade Insights",
			Name:    s.Target,
			Message: "EKS returned no upgrade insights for " + s.Target,
			Fix:     "EKS refreshes insights once a day. Check again later, or start a refresh with aws eks start-insights-refresh --cluster-name " + s.ClusterName + ".",
			Docs:    docsInsights,
		}}, "")
	}
	passing := 0
	var findings []Finding
	for _, in := range s.Insights {
		f := Finding{Level: Warn, Kind: "Insight", Name: `"` + in.Name + `"`, Message: in.Reason, Fix: in.Recommendation, Docs: docsInsights}
		switch in.Status {
		case "PASSING":
			passing++
			continue
		case "ERROR":
			f.Level = Block
		case "UNKNOWN":
			f.Message = "EKS could not evaluate this insight"
			if in.Reason != "" {
				f.Message += ": " + in.Reason
			}
		}
		for i, r := range in.Resources {
			if i == maxInsightResources {
				f.Details = append(f.Details, fmt.Sprintf("+%d more", len(in.Resources)-i))
				break
			}
			f.Details = append(f.Details, r)
		}
		for _, d := range in.Deprecations {
			line := d.Usage + " → " + d.ReplacedWith
			if d.ReplacedWith == "" {
				line = d.Usage + " (no replacement)"
			}
			f.Details = append(f.Details, line)
			for _, c := range d.Clients {
				f.Details = append(f.Details, fmt.Sprintf("  %s: %d requests in the last 30 days", c.UserAgent, c.Requests))
			}
		}
		findings = append(findings, f)
	}
	return withFindings(findings, fmt.Sprintf("%d of %d passing for %s", passing, len(s.Insights), s.Target))
}
