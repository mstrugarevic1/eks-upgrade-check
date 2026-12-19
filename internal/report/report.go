// Package report turns a Snapshot, the check results and the plan into the
// report, and renders it for the terminal or as JSON.
package report

import (
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/checks"
	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
	"github.com/mstrugarevic1/eks-upgrade-check/internal/plan"
)

// Result values.
const (
	NotReady          = "NOT_READY"
	Incomplete        = "INCOMPLETE"
	ReadyWithWarnings = "READY_WITH_WARNINGS"
	Ready             = "READY"
	UpToDate          = "UP_TO_DATE" // already on the latest EKS version; nothing was checked
)

// Report is everything one scan prints.
type Report struct {
	ScannedAt time.Time       `json:"scanned_at"`
	Context   string          `json:"context"`
	Cluster   Cluster         `json:"cluster"`
	Checks    []Check         `json:"checks"`
	Findings  []Finding       `json:"findings"`
	Steps     []plan.Step     `json:"steps"`
	Downtime  []plan.Downtime `json:"downtime"`
	Result    string          `json:"result"`
	ExitCode  int             `json:"exit_code"`
}

// Cluster holds the facts about the cluster. Facts whose source failed to collect
// are left out (null in JSON).
type Cluster struct {
	AWSIdentity         *AWSIdentity `json:"aws_identity"`
	AWSError            string       `json:"aws_error,omitempty"` // why AWS could not be used
	Name                string       `json:"name,omitempty"`
	Region              string       `json:"region,omitempty"`
	CurrentVersion      string       `json:"current_version"`
	TargetVersion       string       `json:"target_version,omitempty"`
	LatestVersion       string       `json:"latest_version,omitempty"`
	Support             *Support     `json:"support"`
	UpgradePolicy       string       `json:"upgrade_policy,omitempty"`
	NodeGroups          []NodeGroup  `json:"node_groups"`
	Karpenter           *Karpenter   `json:"karpenter"`
	SelfManagedNodes    *int         `json:"self_managed_nodes"`
	FargatePods         *int         `json:"fargate_pods"`
	Addons              []Addon      `json:"addons"`
	InsightsRefreshedAt *time.Time   `json:"insights_refreshed_at"`
}

// AWSIdentity is the identity of the AWS credentials used for the scan.
type AWSIdentity struct {
	Account string `json:"account"`
	ARN     string `json:"arn"`
}

// Support is the EKS support status of the current version.
type Support struct {
	Status             string `json:"status"` // STANDARD, EXTENDED or UNSUPPORTED
	StandardSupportEnd string `json:"standard_support_end,omitempty"`
	ExtendedSupportEnd string `json:"extended_support_end,omitempty"`
}

// NodeGroup is a managed node group.
type NodeGroup struct {
	Name              string `json:"name"`
	Nodes             int    `json:"nodes"`
	AMIType           string `json:"ami_type"`
	ReleaseVersion    string `json:"release_version"`
	AvailabilityZones int    `json:"availability_zones"`
}

// Karpenter is the installed Karpenter, if any.
type Karpenter struct {
	Installed      bool                `json:"installed"`
	Version        string              `json:"version,omitempty"`
	NodePools      []string            `json:"node_pools,omitempty"`
	EC2NodeClasses []string            `json:"ec2_node_classes,omitempty"`
	AMISelectors   map[string][]string `json:"ami_selectors,omitempty"` // EC2NodeClass -> alias, AMI ID or "selector"
}

// Addon is a managed or self-managed add-on.
type Addon struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Managed bool   `json:"managed"`
}

// Check is the outcome of one check.
type Check struct {
	Name    string        `json:"name"`
	Status  checks.Status `json:"status"`
	Summary string        `json:"summary"`
}

// Finding is one blocker or warning.
type Finding struct {
	Check    string       `json:"check"`
	Level    checks.Level `json:"level"`
	Resource string       `json:"resource"`
	Message  string       `json:"message"`
	Fix      string       `json:"fix"`
	Docs     string       `json:"docs"`
	Details  []string     `json:"details"`
}

// New builds the report. results, steps and downtime are nil when there is
// nothing to upgrade.
func New(s *cluster.Snapshot, results []checks.Result, steps []plan.Step, downtime []plan.Downtime) *Report {
	r := &Report{
		ScannedAt: s.ScannedAt,
		Context:   s.Context,
		Cluster:   clusterFacts(s),
		Checks:    []Check{},
		Findings:  []Finding{},
		Steps:     append([]plan.Step{}, steps...),
		Downtime:  append([]plan.Downtime{}, downtime...),
	}
	for _, res := range results {
		r.Checks = append(r.Checks, Check{Name: res.Check, Status: res.Status, Summary: res.Summary})
		for _, f := range res.Findings {
			r.Findings = append(r.Findings, Finding{
				Check:    res.Check,
				Level:    f.Level,
				Resource: f.Resource(),
				Message:  f.Message,
				Fix:      f.Fix,
				Docs:     f.Docs,
				Details:  append([]string{}, f.Details...),
			})
		}
	}
	if s.Target == "" {
		r.Result, r.ExitCode = UpToDate, 0
		return r
	}
	r.Result, r.ExitCode = Outcome(r.Count(checks.Block), r.NotChecked(), r.Count(checks.Warn))
	return r
}

// Count returns the number of findings with the level.
func (r *Report) Count(l checks.Level) int {
	n := 0
	for _, f := range r.Findings {
		if f.Level == l {
			n++
		}
	}
	return n
}

// NotChecked returns the number of checks that could not run.
func (r *Report) NotChecked() int {
	n := 0
	for _, c := range r.Checks {
		if c.Status == checks.StatusNotChecked {
			n++
		}
	}
	return n
}

// Outcome returns the result and exit code. Precedence: blockers (2), then
// checks that could not run (3), then warnings (1).
func Outcome(blockers, notChecked, warnings int) (string, int) {
	switch {
	case blockers > 0:
		return NotReady, 2
	case notChecked > 0:
		return Incomplete, 3
	case warnings > 0:
		return ReadyWithWarnings, 1
	}
	return Ready, 0
}

func clusterFacts(s *cluster.Snapshot) Cluster {
	c := Cluster{
		Name:           s.ClusterName,
		Region:         s.Region,
		CurrentVersion: s.Current,
		TargetVersion:  s.Target,
		LatestVersion:  s.Latest,
	}
	ok := func(srcs ...cluster.Source) bool { return s.Failed(srcs...) == nil }

	if id := s.AWSIdentity; id != nil {
		c.AWSIdentity = &AWSIdentity{Account: id.Account, ARN: id.ARN}
	}
	if s.AWSError != nil {
		c.AWSError = s.AWSError.Reason
	}

	if ok(cluster.SourceEKSVersions) {
		c.Support = support(s)
	}
	if ok(cluster.SourceEKSCluster) && s.Cluster != nil && s.Cluster.UpgradePolicy != nil {
		c.UpgradePolicy = string(s.Cluster.UpgradePolicy.SupportType)
	}
	if ok(cluster.SourceNodeGroups, cluster.SourceNodes) {
		c.NodeGroups = []NodeGroup{}
		for _, g := range s.NodeGroups {
			nodes := 0
			for _, n := range s.Nodes {
				if n.Labels[checks.NodegroupLabel] == g.Name {
					nodes++
				}
			}
			c.NodeGroups = append(c.NodeGroups, NodeGroup{
				Name:              g.Name,
				Nodes:             nodes,
				AMIType:           g.AMIType,
				ReleaseVersion:    g.ReleaseVersion,
				AvailabilityZones: checks.AZCount(s, g),
			})
		}
	}
	if ok(cluster.SourceDeployments, cluster.SourceKarpenter) {
		c.Karpenter = &Karpenter{}
		if k := s.Karpenter; k != nil {
			c.Karpenter = &Karpenter{Installed: true, Version: checks.VersionTag(k.Tag), AMISelectors: map[string][]string{}}
			for _, np := range k.NodePools {
				c.Karpenter.NodePools = append(c.Karpenter.NodePools, np.Name)
			}
			for _, nc := range k.NodeClasses {
				c.Karpenter.EC2NodeClasses = append(c.Karpenter.EC2NodeClasses, nc.Name)
				c.Karpenter.AMISelectors[nc.Name] = nc.AMITerms
			}
		}
	}
	if ok(cluster.SourceNodes) {
		n := 0
		for _, node := range s.Nodes {
			if checks.SelfManaged(node) {
				n++
			}
		}
		c.SelfManagedNodes = &n
	}
	if ok(cluster.SourcePods) {
		n := checks.FargatePods(s)
		c.FargatePods = &n
	}
	if ok(cluster.SourceAddons) && s.Target != "" {
		c.Addons = []Addon{}
		for _, a := range s.Addons {
			c.Addons = append(c.Addons, Addon{Name: a.Name, Version: a.Version, Managed: true})
		}
		for _, a := range s.SelfManagedAddons {
			c.Addons = append(c.Addons, Addon{Name: a.Name, Version: a.Tag})
		}
	}
	if ok(cluster.SourceInsights) && len(s.Insights) > 0 {
		var last time.Time
		for _, in := range s.Insights {
			if in.LastRefresh.After(last) {
				last = in.LastRefresh
			}
		}
		if !last.IsZero() {
			last = last.UTC()
			c.InsightsRefreshedAt = &last
		}
	}
	return c
}

func support(s *cluster.Snapshot) *Support {
	info, found := s.Versions[s.Current]
	if !found {
		return nil
	}
	std, ext := awssdk.ToTime(info.EndOfStandardSupportDate), awssdk.ToTime(info.EndOfExtendedSupportDate)
	if std.IsZero() {
		return nil
	}
	sup := &Support{Status: "STANDARD", StandardSupportEnd: std.Format(time.DateOnly)}
	if !ext.IsZero() {
		sup.ExtendedSupportEnd = ext.Format(time.DateOnly)
	}
	switch {
	case !ext.IsZero() && s.ScannedAt.After(ext):
		sup.Status = "UNSUPPORTED"
	case s.ScannedAt.After(std):
		sup.Status = "EXTENDED"
	}
	return sup
}
