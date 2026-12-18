package checks

import (
	"fmt"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

var amisCheck = Check{
	Name:  "Node AMIs",
	Needs: []cluster.Source{cluster.SourceNodeGroups, cluster.SourceAMIs},
	Run:   checkAMIs,
}

func checkAMIs(s *cluster.Snapshot) Result {
	if len(s.NodeGroups) == 0 {
		return ok("no managed node groups")
	}
	var findings []Finding
	unknown := 0
	for _, g := range s.NodeGroups {
		if _, known := cluster.AMIParameters[g.AMIType]; !known {
			unknown++
		}
		if g.TargetReleaseMissing {
			findings = append(findings, Finding{
				Level:   Warn,
				Kind:    "Node group",
				Name:    g.Name,
				Message: fmt.Sprintf("no %s release published for Kubernetes %s", g.AMIType, s.Target),
				Fix:     "Move the node group to an AMI type that supports the target version.",
			})
		}
	}
	summary := fmt.Sprintf("AMI published for %s for every node group", s.Target)
	if unknown > 0 {
		summary = fmt.Sprintf("AMI published for %s for %s; %d with a custom or other AMI type (see upgrade steps)",
			s.Target, Plural(len(s.NodeGroups)-unknown, "node group"), unknown)
	}
	return withFindings(findings, summary)
}
