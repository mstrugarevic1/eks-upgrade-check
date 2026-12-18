package report

import (
	"encoding/json"
	"io"

	"github.com/mstrugarevic1/eks-upgrade-check/internal/engine"
)

// JSON writes {"reports": [...]} with one entry per scanned cluster.
func JSON(w io.Writer, reports []*engine.Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(struct {
		Reports []*engine.Report `json:"reports"`
	}{reports})
}
