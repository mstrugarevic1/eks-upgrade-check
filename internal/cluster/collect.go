package cluster

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"k8s.io/apimachinery/pkg/util/version"
)

// Options select the cluster and the target version.
type Options struct {
	Context     string // kubeconfig context; "" is the current context
	Target      string // "1.35"; "" is current + 1
	ClusterName string // EKS cluster name; "" reads it from the kubeconfig
	Region      string // AWS region; "" reads it from the kubeconfig
}

// CallError is a failed API call. Call is the IAM action for AWS calls.
type CallError struct {
	Call string
	Err  error
}

func (e *CallError) Error() string { return e.Call + ": " + e.Err.Error() }
func (e *CallError) Unwrap() error { return e.Err }

// Collect reads the cluster. It returns an error only when the cluster can't be
// reached or the target version is invalid; every other failure goes into
// Snapshot.Errors.
func Collect(ctx context.Context, opt Options) (*Snapshot, error) {
	kube, err := NewKube(opt.Context)
	if err != nil {
		return nil, err
	}
	s := &Snapshot{Context: kube.Context, ScannedAt: time.Now().UTC(), Errors: map[Source]error{}}
	start := time.Now()
	s.Current, err = kube.serverVersion()
	slog.Debug("api call", "source", "kubernetes", "call", "get /version", "duration", time.Since(start).Round(time.Millisecond))
	if err != nil {
		return nil, fmt.Errorf("cannot reach the cluster (context %s): %w", kube.Context, err)
	}
	if s.Target, err = pickTarget(s.Current, opt.Target); err != nil {
		return nil, err
	}

	s.ClusterName, s.Region, _ = ParseClusterName(kube.Cluster)
	if opt.ClusterName != "" {
		s.ClusterName = opt.ClusterName
	}
	if opt.Region != "" {
		s.Region = opt.Region
	}
	var aws *AWS
	if s.ClusterName == "" || s.Region == "" {
		err = fmt.Errorf("cannot read the EKS cluster name and region from kubeconfig cluster %q; pass --cluster and --region", kube.Cluster)
	} else {
		aws, err = NewAWS(ctx, s.ClusterName, s.Region)
	}
	if err != nil {
		for _, src := range AWSSources {
			s.Errors[src] = err
		}
	}

	c := &collector{ctx: ctx, s: s, kube: kube, aws: aws}
	if aws != nil {
		c.eksVersions()
		if s.Latest != "" {
			latest := version.MustParseMajorMinor(s.Latest)
			if version.MustParseMajorMinor(s.Target).GreaterThan(latest) {
				if opt.Target != "" {
					return nil, fmt.Errorf("%s is not available on EKS yet (latest: %s)", s.Target, s.Latest)
				}
				s.Target = "" // already on the latest version
			}
		}
	}
	c.run()
	return s, nil
}

var minorRe = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)

// ValidateTarget checks that a --target-version flag is a major.minor version such as 1.35.
// version.ParseMajorMinor alone also accepts "1.3x" and "1.35.0".
func ValidateTarget(flag string) error {
	if !minorRe.MatchString(flag) {
		return fmt.Errorf("--target-version %q is not a valid major.minor version", flag)
	}
	return nil
}

// pickTarget validates the --target-version flag; an empty flag means current + 1.
func pickTarget(current, flag string) (string, error) {
	cur := version.MustParseMajorMinor(current)
	next := fmt.Sprintf("%d.%d", cur.Major(), cur.Minor()+1)
	if flag == "" {
		return next, nil
	}
	if err := ValidateTarget(flag); err != nil {
		return "", err
	}
	t := version.MustParseMajorMinor(flag)
	switch {
	case !t.GreaterThan(cur):
		return "", fmt.Errorf("cluster is on %s; --target-version must be newer", current)
	case t.GreaterThan(version.MustParseMajorMinor(next)):
		return "", fmt.Errorf("EKS upgrades one minor version at a time; the next version is %s", next)
	}
	return minorKey(t), nil
}

// collector runs the API calls sequentially and fills the Snapshot.
type collector struct {
	ctx  context.Context
	s    *Snapshot
	kube *Kube
	aws  *AWS // nil when AWS is not available; the AWS sources are already failed
}

// run collects everything after the EKS versions.
func (c *collector) run() {
	c.kubernetes()
	if c.aws == nil {
		return
	}
	c.eksCluster()
	c.nodeGroups()
	c.fargate()
	c.subnets()
	c.eniQuota()
	if c.s.Target == "" {
		return // nothing to upgrade; target-specific data is not needed
	}
	c.insights()
	c.addons()
	c.amis()
}

// call runs one API call for src, logs it and records the first error of src.
// f returns the number of items read.
func (c *collector) call(src Source, name string, f func() (int, error)) bool {
	start := time.Now()
	n, err := f()
	attrs := []any{"source", src, "call", name, "items", n, "duration", time.Since(start).Round(time.Millisecond)}
	if err != nil {
		attrs = append(attrs, "error", err)
	}
	slog.Debug("api call", attrs...)
	if err != nil {
		c.fail(src, &CallError{Call: name, Err: err})
		return false
	}
	return true
}

func (c *collector) fail(src Source, err error) {
	if c.s.Errors[src] == nil {
		c.s.Errors[src] = err
	}
}
