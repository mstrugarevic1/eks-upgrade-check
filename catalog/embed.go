// Package catalog holds the embedded catalog source data.
package catalog

import _ "embed"

// Data is the raw content of deprecations.yaml.
//
//go:embed deprecations.yaml
var Data []byte
