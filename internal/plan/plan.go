// Package plan builds the upgrade steps and the list of workloads with downtime.
// Like the checks, it makes no API calls; it only prints commands.
package plan

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/version"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/checks"
	"github.com/mstrugarevic1/eks-upgrade-check/internal/cluster"
)

// Step is one upgrade step. Items are the per-resource updates with their command.
type Step struct {
	Title string   `json:"title"`
	Items []Item   `json:"items,omitempty"`
	Notes []string `json:"notes,omitempty"`
}

// Item is one update in a step. Name, From and To are empty for a bare command.
type Item struct {
	Name    string `json:"name,omitempty"`
	From    string `json:"from,omitempty"`
	To      string `json:"to,omitempty"`
	Command string `json:"command,omitempty"`
}

// Downtime is a workload that is unavailable while its node is replaced.
type Downtime struct {
	Resource string `json:"resource"`
	Reason   string `json:"reason"`
}

// Build returns the steps that apply, in order, and the workloads with downtime.
// Steps that need a source that failed to collect are left out.
func Build(s *cluster.Snapshot, results []checks.Result) ([]Step, []Downtime) {
	b := builder{s: s}
	b.blockers(results)
	b.controlPlane()
	b.addons()
	b.nodeGroups()
	b.karpenter()
	b.autoMode()
	b.selfManagedNodes()
	b.fargate()
	return b.steps, downtime(s)
}

type builder struct {
	s      *cluster.Snapshot
	steps  []Step
	cpStep int // number of the control plane step; 0 when it is not printed
}

func (b *builder) add(st Step) { b.steps = append(b.steps, st) }

func (b *builder) ok(srcs ...cluster.Source) bool { return b.s.Failed(srcs...) == nil }

func (b *builder) blockers(results []checks.Result) {
	n := 0
	for _, r := range results {
		for _, f := range r.Findings {
			if f.Level == checks.Block {
				n++
			}
		}
	}
	if n > 0 {
		b.add(Step{Title: "Fix the " + checks.Plural(n, "blocker")})
	}
}

func (b *builder) controlPlane() {
	s := b.s
	if s.ClusterName == "" || s.Region == "" {
		return
	}
	b.add(Step{
		Title: "Upgrade the control plane to " + s.Target,
		Items: []Item{{Command: fmt.Sprintf("aws eks update-cluster-version --region %s --name %s --kubernetes-version %s", s.Region, s.ClusterName, s.Target)}},
	})
	b.cpStep = len(b.steps)
}

// afterControlPlane names the control plane step for steps that depend on it.
func (b *builder) afterControlPlane() string {
	if b.cpStep == 0 {
		return "after the control plane upgrade"
	}
	return fmt.Sprintf("after step %d", b.cpStep)
}

func (b *builder) addons() {
	s := b.s
	if !b.ok(cluster.SourceAddons) {
		return
	}
	var st Step
	for _, a := range s.Addons {
		to := a.Default
		if to == "" {
			to = a.Latest
		}
		if !needsUpdate(a.Version, to) {
			continue
		}
		st.Items = append(st.Items, Item{
			Name: a.Name, From: a.Version, To: to,
			Command: fmt.Sprintf("aws eks update-addon --region %s --cluster-name %s --addon-name %s --addon-version %s", s.Region, s.ClusterName, a.Name, to),
		})
		if a.Configured {
			st.Notes = append(st.Notes, fmt.Sprintf("%s has custom configuration; check it with aws eks describe-addon-configuration --addon-name %s --addon-version %s", a.Name, a.Name, to))
		}
	}
	for _, a := range s.SelfManagedAddons {
		if needsUpdate(a.Tag, a.Default) {
			st.Notes = append(st.Notes, fmt.Sprintf("Self-managed %s: set the image tag to %s yourself.", a.Name, a.Default))
		}
	}
	switch {
	case len(st.Items) > 0:
		st.Title = "Update the managed add-ons"
	case len(st.Notes) > 0:
		st.Title = "Update the self-managed add-ons"
	default:
		return
	}
	b.add(st)
}

// needsUpdate reports whether the plan should move an add-on from current to
// target. It never suggests a downgrade; versions that don't parse are compared as text.
func needsUpdate(current, target string) bool {
	if target == "" {
		return false
	}
	cur, errCur := version.ParseSemantic(current)
	to, errTo := version.ParseSemantic(target)
	if errCur != nil || errTo != nil {
		return current != target
	}
	return cur.LessThan(to)
}

func (b *builder) nodeGroups() {
	s := b.s
	if !b.ok(cluster.SourceNodeGroups) || len(s.NodeGroups) == 0 {
		return
	}
	st := Step{Title: "Update the managed node groups"}
	for _, g := range s.NodeGroups {
		_, known := cluster.AMIParameters[g.AMIType]
		switch {
		case g.AMIType == "CUSTOM":
			st.Notes = append(st.Notes, g.Name+": update the AMI in the launch template yourself.")
		case !known:
			st.Notes = append(st.Notes, fmt.Sprintf("%s: check the %s release for %s yourself.", g.Name, g.AMIType, s.Target))
		case g.TargetReleaseMissing:
			st.Notes = append(st.Notes, fmt.Sprintf("%s: no %s release for %s yet (see WARNINGS).", g.Name, g.AMIType, s.Target))
		case g.TargetRelease == "": // the AMI release could not be read
			st.Items = append(st.Items, Item{
				Name: g.Name, From: g.ReleaseVersion, To: "latest AMI for " + s.Target,
				Command: fmt.Sprintf("aws eks update-nodegroup-version --region %s --cluster-name %s --nodegroup-name %s --kubernetes-version %s",
					s.Region, s.ClusterName, g.Name, s.Target),
			})
			st.Notes = append(st.Notes, g.Name+": AMI release not checked (see CHECKS); without --release-version EKS uses the latest one.")
		default:
			st.Items = append(st.Items, Item{
				Name: g.Name, From: g.ReleaseVersion, To: g.TargetRelease,
				Command: fmt.Sprintf("aws eks update-nodegroup-version --region %s --cluster-name %s --nodegroup-name %s --kubernetes-version %s --release-version %s",
					s.Region, s.ClusterName, g.Name, s.Target, g.TargetRelease),
			})
		}
	}
	for _, g := range s.NodeGroups {
		if names := pinned(s, checks.NodegroupLabel, g.Name); len(names) > 0 {
			st.Notes = append(st.Notes, fmt.Sprintf("Pinned to %s (fine for this in-place update; change them before moving to a new node group): %s", g.Name, strings.Join(names, ", ")))
		}
	}
	b.add(st)
}

func (b *builder) karpenter() {
	s := b.s
	k := s.Karpenter
	if !b.ok(cluster.SourceDeployments, cluster.SourceKarpenter) || k == nil || len(k.NodeClasses) == 0 {
		return
	}
	var latest []string
	var st Step
	for _, nc := range k.NodeClasses {
		if checks.PinnedAMI(nc) || checks.NoAL2AMI(nc, s.Target) {
			st.Notes = append(st.Notes, fmt.Sprintf("Update amiSelectorTerms in EC2NodeClass %s for %s; drift then replaces its nodes.", nc.Name, s.Target))
			continue
		}
		latest = append(latest, fmt.Sprintf("EC2NodeClass %s uses %s", nc.Name, strings.Join(nc.AMITerms, ", ")))
	}
	st.Title = "Karpenter nodes are replaced by drift " + b.afterControlPlane()
	if len(latest) > 0 {
		st.Title += " (" + strings.Join(latest, "; ") + ")"
	}
	for _, np := range k.NodePools {
		if names := pinned(s, checks.NodepoolLabel, np.Name); len(names) > 0 {
			st.Notes = append(st.Notes, fmt.Sprintf("Pinned to NodePool %s (fine for drift; change them before moving to a new NodePool): %s", np.Name, strings.Join(names, ", ")))
		}
	}
	b.add(st)
}

func (b *builder) autoMode() {
	if n := checks.AutoModeNodes(b.s); n > 0 {
		b.add(Step{Title: fmt.Sprintf("EKS Auto Mode replaces its %s %s", checks.Plural(n, "node"), b.afterControlPlane())})
	}
}

func (b *builder) selfManagedNodes() {
	if !b.ok(cluster.SourceNodes) {
		return
	}
	n := 0
	for _, node := range b.s.Nodes {
		if checks.SelfManaged(node) {
			n++
		}
	}
	if n > 0 {
		b.add(Step{Title: fmt.Sprintf("Replace the %s yourself (new AMI in their launch template)", checks.Plural(n, "self-managed node"))})
	}
}

func (b *builder) fargate() {
	if !b.ok(cluster.SourcePods) {
		return
	}
	if n := checks.FargatePods(b.s); n > 0 {
		b.add(Step{Title: fmt.Sprintf("Restart the %s %s; they keep their kubelet version until recreated", checks.Plural(n, "Fargate pod"), b.afterControlPlane())})
	}
}

// pinned lists the workloads ("namespace/name") whose pods require the node label key=value.
func pinned(s *cluster.Snapshot, key, value string) []string {
	var names []string
	for _, w := range checks.Workloads(s) {
		if slices.Contains(checks.NodePins(w.Template.Spec)[key], value) {
			names = append(names, w.Namespace+"/"+w.Name)
		}
	}
	slices.Sort(names)
	return names
}

// downtime lists Deployments and StatefulSets with one replica, except the ones
// that are already unavailable or covered by a blocking PDB. EKS Auto Mode replaces nodes despite PDBs, so
// nothing is left out there.
func downtime(s *cluster.Snapshot) []Downtime {
	var out []Downtime
	onlyAuto := checks.OnlyAutoMode(s)
	for _, w := range checks.Workloads(s) {
		if w.Replicas != nil && *w.Replicas != 1 { // nil defaults to 1
			continue
		}
		if w.Available == 0 {
			continue
		}
		if !onlyAuto && checks.BlockedByPDB(s, w.Namespace, w.Template.Labels) {
			continue
		}
		out = append(out, Downtime{Resource: w.Kind + " " + w.Namespace + "/" + w.Name, Reason: "1 replica"})
	}
	slices.SortFunc(out, func(a, b Downtime) int { return strings.Compare(a.Resource, b.Resource) })
	return out
}
