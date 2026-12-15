// Package catalog parses the embedded deprecation catalog.
package catalog

import (
	"fmt"

	"k8s.io/apimachinery/pkg/util/version"
	"sigs.k8s.io/yaml"

	source "github.com/mstrugarevic1/eks-upgrade-check/catalog"
)

// API is a deprecated or removed Kubernetes API.
type API struct {
	Group        string `json:"group"`
	Version      string `json:"version"`
	Kind         string `json:"kind"`
	Resource     string `json:"resource"`
	DeprecatedIn string `json:"deprecated_in"`
	RemovedIn    string `json:"removed_in"`
	Replacement  string `json:"replacement"`
}

// GroupVersion returns the API in "group/version" form ("v1" for the core group).
func (a API) GroupVersion() string {
	if a.Group == "" {
		return a.Version
	}
	return a.Group + "/" + a.Version
}

// Catalog is the parsed catalog.
type Catalog struct {
	APIs      []API             `json:"apis"`
	Karpenter map[string]string `json:"karpenter"`
}

// Default is the catalog embedded in the binary.
var Default = mustParse(source.Data)

func mustParse(data []byte) *Catalog {
	c, err := Parse(data)
	if err != nil {
		panic(fmt.Sprintf("embedded catalog is invalid: %v", err))
	}
	return c
}

// Parse parses and validates catalog YAML.
func Parse(data []byte) (*Catalog, error) {
	var c Catalog
	if err := yaml.UnmarshalStrict(data, &c); err != nil {
		return nil, err
	}
	for _, a := range c.APIs {
		if a.Resource == "" || a.Version == "" {
			return nil, fmt.Errorf("api %s %s: resource and version are required", a.GroupVersion(), a.Kind)
		}
		for _, v := range []string{a.DeprecatedIn, a.RemovedIn} {
			if _, err := version.ParseMajorMinor(v); err != nil {
				return nil, fmt.Errorf("api %s %s: %w", a.GroupVersion(), a.Kind, err)
			}
		}
	}
	for k, v := range c.Karpenter {
		if _, err := version.ParseGeneric(v); err != nil {
			return nil, fmt.Errorf("karpenter %s: %w", k, err)
		}
	}
	return &c, nil
}

// MinorKey formats a version as the "major.minor" key used in the catalog.
func MinorKey(v *version.Version) string {
	return fmt.Sprintf("%d.%d", v.Major(), v.Minor())
}
