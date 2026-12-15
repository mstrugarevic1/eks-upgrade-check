package aws

import "testing"

func TestParseClusterName(t *testing.T) {
	cases := []struct {
		in, name, region string
		ok               bool
	}{
		{"arn:aws:eks:eu-west-1:123456789012:cluster/prod", "prod", "eu-west-1", true},
		{"prod.us-east-1.eksctl.io", "prod", "us-east-1", true},
		{"kind-kind", "", "", false},
		{"arn:aws:iam::123456789012:role/x", "", "", false},
	}
	for _, c := range cases {
		name, region, ok := ParseClusterName(c.in)
		if name != c.name || region != c.region || ok != c.ok {
			t.Errorf("ParseClusterName(%q) = %q, %q, %v", c.in, name, region, ok)
		}
	}
}
