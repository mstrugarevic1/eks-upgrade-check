package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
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
	s.Current, err = kube.serverVersion(ctx)
	slog.Debug("api call", "source", "kubernetes", "call", "get /version", "duration", time.Since(start).Round(time.Millisecond))
	if err != nil {
		return nil, fmt.Errorf("cannot reach the cluster (context %s): %w", kube.Context, err)
	}
	if s.Target, err = pickTarget(s.Current, opt.Target); err != nil {
		return nil, err
	}

	name, region, account, _ := ParseClusterName(kube.Cluster)
	s.ClusterName, s.Region = name, region
	if opt.ClusterName != "" {
		s.ClusterName = opt.ClusterName
	}
	if opt.Region != "" {
		s.Region = opt.Region
	}
	if s.ClusterName != name {
		account = "" // the kubeconfig ARN is for another cluster
	}

	c := &collector{ctx: ctx, s: s, kube: kube}
	var unavailable *AWSUnavailableError
	if s.ClusterName == "" || s.Region == "" {
		unavailable = &AWSUnavailableError{Reason: fmt.Sprintf("cannot read the EKS cluster name and region from kubeconfig cluster %q; pass --cluster and --region", kube.Cluster)}
	} else if c.aws, err = NewAWS(ctx, s.ClusterName, s.Region); err != nil {
		slog.Debug("aws setup failed", "error", err)
		unavailable = credentialsError(err)
	}
	if err := c.collect(opt.Target != "", account, unavailable); err != nil {
		return nil, err
	}
	return s, nil
}

// AWSUnavailableError means no AWS call can succeed, so none is made after it.
type AWSUnavailableError struct{ Reason string }

func (e *AWSUnavailableError) Error() string { return e.Reason }

func credentialsError(err error) *AWSUnavailableError {
	code := ""
	var ae smithy.APIError
	if errors.As(err, &ae) {
		code = ae.ErrorCode()
	} else {
		var ce *CallError
		if errors.As(err, &ce) {
			err = ce.Err
		}
		code = OneLine(err.Error(), 80)
	}
	return &AWSUnavailableError{Reason: fmt.Sprintf(`no valid AWS credentials (%s); run "aws sso login" or set AWS_PROFILE`, code)}
}

// collect runs every collector after the cluster version is known. unavailable is
// set when AWS can't be used; otherwise the caller identity is checked first.
// explicitTarget means the target came from --target-version.
func (c *collector) collect(explicitTarget bool, clusterAccount string, unavailable *AWSUnavailableError) error {
	s := c.s
	if unavailable == nil {
		unavailable = c.identity(clusterAccount)
	}
	if unavailable != nil {
		s.AWSError = unavailable
		for _, src := range AWSSources {
			s.Errors[src] = unavailable
		}
		c.aws = nil
	}
	if c.aws != nil {
		c.eksVersions()
		if s.Latest != "" {
			latest := version.MustParseMajorMinor(s.Latest)
			if version.MustParseMajorMinor(s.Target).GreaterThan(latest) {
				if explicitTarget {
					return fmt.Errorf("%s is not available on EKS yet (latest: %s)", s.Target, s.Latest)
				}
				s.Target = "" // already on the latest version
			}
		}
	}
	c.run()
	return nil
}

// identity checks the AWS credentials with sts:GetCallerIdentity, which needs no
// IAM permission, and that they belong to the cluster's account.
func (c *collector) identity(clusterAccount string) *AWSUnavailableError {
	var id AWSIdentity
	ok := c.call(SourceAWSIdentity, "sts:GetCallerIdentity", func() (int, error) {
		out, err := c.aws.STS.GetCallerIdentity(c.ctx, &sts.GetCallerIdentityInput{})
		if err != nil {
			return 0, err
		}
		id = AWSIdentity{Account: awssdk.ToString(out.Account), ARN: awssdk.ToString(out.Arn)}
		return 1, nil
	})
	if !ok {
		return credentialsError(c.s.Errors[SourceAWSIdentity])
	}
	if clusterAccount != "" && id.Account != clusterAccount {
		return &AWSUnavailableError{Reason: fmt.Sprintf("AWS credentials are for account %s, the cluster is in account %s; set AWS_PROFILE", id.Account, clusterAccount)}
	}
	c.s.AWSIdentity = &id
	return nil
}

// OneLine returns the first line of s, cut to at most max runes with "…".
func OneLine(s string, max int) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if r := []rune(s); len(r) > max {
		return string(r[:max-1]) + "…"
	}
	return s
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
