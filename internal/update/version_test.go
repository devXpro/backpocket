package update

import "testing"

func TestVersionOrder(t *testing.T) {
	// Each is older than the next (semver's own example, plus ours).
	order := []string{"0.9.9", "1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2",
		"1.0.0-beta.11", "1.0.0-rc.1", "1.0.0", "v1.0.1", "1.1.0-beta.1", "1.1.0", "1.10.0", "2.0.0"}
	for i := 0; i+1 < len(order); i++ {
		a, err := ParseVersion(order[i])
		if err != nil {
			t.Fatal(err)
		}
		b, err := ParseVersion(order[i+1])
		if err != nil {
			t.Fatal(err)
		}
		if a.Compare(b) != -1 || b.Compare(a) != 1 || a.Compare(a) != 0 {
			t.Errorf("%s < %s: got %d / %d", order[i], order[i+1], a.Compare(b), b.Compare(a))
		}
	}
	if v, _ := ParseVersion("v1.2.3-beta.4"); v.String() != "1.2.3-beta.4" {
		t.Errorf("String = %q", v.String())
	}
	for _, bad := range []string{"", "dev", "1.2", "1.2.3.4", "01.2.3", "1.2.x", "1.2.3-", "1.2.3-beta..1", "1.2.3-b_1", "1.2.3+build", "-1.2.3"} {
		if _, err := ParseVersion(bad); err == nil {
			t.Errorf("%q must not parse", bad)
		}
	}
}
