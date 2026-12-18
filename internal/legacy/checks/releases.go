package checks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"k8s.io/apimachinery/pkg/util/version"
)

// StableURL holds the latest stable upstream Kubernetes release.
const StableURL = "https://dl.k8s.io/release/stable.txt"

// Releases describes the Kubernetes versions available for the cluster.
type Releases struct {
	Latest *version.Version                              // newest minor version; nil when unknown
	EKS    map[string]ekstypes.ClusterVersionInformation // EKS support data per "major.minor"; nil outside EKS
	Err    error                                         // why Latest is unknown
}

// LoadReleases reads the available versions from EKS with provider "eks",
// otherwise the latest stable release from stableURL.
func LoadReleases(ctx context.Context, sc *ScanContext, stableURL string) Releases {
	if sc.Provider == "eks" {
		if _, err := eksOnly(sc); err != nil {
			return Releases{Err: err}
		}
		return eksReleases(ctx, sc.AWSClient.EKS)
	}
	latest, err := stableRelease(ctx, stableURL)
	return Releases{Latest: latest, Err: err}
}

func eksReleases(ctx context.Context, api eks.DescribeClusterVersionsAPIClient) Releases {
	r := Releases{EKS: map[string]ekstypes.ClusterVersionInformation{}}
	p := eks.NewDescribeClusterVersionsPaginator(api, &eks.DescribeClusterVersionsInput{ClusterType: awssdk.String("eks"), IncludeAll: awssdk.Bool(true)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return Releases{Err: fmt.Errorf("describe cluster versions: %w", err)}
		}
		for _, info := range page.ClusterVersions {
			key := awssdk.ToString(info.ClusterVersion)
			v, err := version.ParseMajorMinor(key)
			if err != nil {
				continue
			}
			r.EKS[key] = info
			if r.Latest == nil || v.GreaterThan(r.Latest) {
				r.Latest = v
			}
		}
	}
	if r.Latest == nil {
		r.Err = errors.New("EKS returned no cluster versions")
	}
	return r
}

func stableRelease(ctx context.Context, url string) (*version.Version, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return nil, err
	}
	v, err := version.ParseGeneric(strings.TrimSpace(string(body)))
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", url, err)
	}
	return version.MajorMinor(v.Major(), v.Minor()), nil
}
