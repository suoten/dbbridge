package service

import "testing"

func TestNormalizeVersion(t *testing.T) {
	cases := []struct{ in, want string }{
		{"v2.1.0", "2.1.0"},
		{"V2.1.0", "2.1.0"},
		{"2.1.0", "2.1.0"},
		{"v2.1.0-beta1", "2.1.0"},
		{"  v2.2  ", "2.2"},
		{"", ""},
		{"abc", ""},
		{"v2.x.1", ""},
	}
	for _, c := range cases {
		if got := normalizeVersion(c.in); got != c.want {
			t.Errorf("normalizeVersion(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestCompareSemver(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"2.1.0", "2.0.3", 1},
		{"2.0.3", "2.1.0", -1},
		{"2.1.0", "2.1.0", 0},
		{"2.1", "2.1.0", 0},
		{"3.0.0", "2.9.9", 1},
		{"2.10.0", "2.9.0", 1},
	}
	for _, c := range cases {
		if got := compareSemver(c.a, c.b); got != c.want {
			t.Errorf("compareSemver(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}
