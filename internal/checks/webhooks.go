package checks

import (
	"fmt"
	"strings"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

var webhooksCheck = Check{
	Name:  "Webhooks",
	Needs: []cluster.Source{cluster.SourceWebhooks},
	Run:   checkWebhooks,
}

// checkWebhooks finds fail-closed webhooks whose service has no ready endpoints.
// Such webhooks reject matching API requests, which can stall drains and upgrades.
func checkWebhooks(s *cluster.Snapshot) Result {
	services, urls := 0, 0
	var findings []Finding
	for _, w := range s.Webhooks {
		if w.Service == "" {
			urls++
			continue
		}
		services++
		if w.ReadyEndpoints > 0 {
			continue
		}
		kind := strings.ToLower(strings.TrimSuffix(w.Kind, "WebhookConfiguration"))
		findings = append(findings, Finding{
			Level:   Warn,
			Kind:    w.Kind,
			Name:    w.Config,
			Message: fmt.Sprintf("fail-closed %s webhook %s, service %s has no ready endpoints", kind, w.Name, w.Service),
			Fix:     "Until the service has a ready pod, the API server rejects every request this webhook matches, which can include new pods. Fix the pods behind the service. If that is not possible, set failurePolicy: Ignore for the upgrade; requests then pass without this webhook, so set it back afterwards.",
			Docs:    docsWebhooks,
		})
	}
	var summary string
	switch {
	case services == 0 && urls == 0:
		summary = "no fail-closed webhooks"
	case services == 0:
		summary = fmt.Sprintf("%d fail-closed with an external URL (not checked)", urls)
	default:
		summary = fmt.Sprintf("%d fail-closed, all with ready endpoints", services)
		if urls > 0 {
			summary += fmt.Sprintf("; %d with an external URL (not checked)", urls)
		}
	}
	return withFindings(findings, summary)
}
