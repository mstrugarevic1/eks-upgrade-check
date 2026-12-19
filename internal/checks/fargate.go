package checks

import (
	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

var fargateCheck = Check{
	Name:  "Fargate",
	Needs: []cluster.Source{cluster.SourceFargate, cluster.SourcePods},
	Run:   checkFargate,
}

func checkFargate(s *cluster.Snapshot) Result {
	if len(s.FargateProfiles) == 0 {
		return notUsed()
	}
	var findings []Finding
	for _, p := range s.FargateProfiles {
		if p.Status != ekstypes.FargateProfileStatusActive {
			findings = append(findings, Finding{
				Level:   Warn,
				Kind:    "Fargate profile",
				Name:    awssdk.ToString(p.FargateProfileName),
				Message: "profile status " + string(p.Status),
				Fix:     "Wait if the profile is being created or deleted. If it failed, check it with aws eks describe-fargate-profile and create it again.",
				Docs:    docsFargate,
			})
		}
	}
	return withFindings(findings, Plural(len(s.FargateProfiles), "profile")+" active")
}

// FargateProfileLabel marks pods that run on Fargate.
const FargateProfileLabel = "eks.amazonaws.com/fargate-profile"

// FargatePods counts the pods that run on Fargate.
func FargatePods(s *cluster.Snapshot) int {
	n := 0
	for _, p := range s.Pods {
		if _, ok := p.Labels[FargateProfileLabel]; ok {
			n++
		}
	}
	return n
}
