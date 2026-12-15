package catalog

import "testing"

func TestDefaultCatalogLoads(t *testing.T) {
	if len(Default.APIs) == 0 || len(Default.Versions) == 0 || len(Default.Karpenter) == 0 {
		t.Fatalf("embedded catalog is missing sections: %+v", Default)
	}
}

func TestParseRejectsBadVersion(t *testing.T) {
	_, err := Parse([]byte(`latest: "1.30"
apis:
  - {group: batch, version: v1beta1, kind: CronJob, resource: cronjobs, deprecated_in: "x", removed_in: "1.25"}
`))
	if err == nil {
		t.Fatal("expected error for invalid deprecated_in")
	}
}
