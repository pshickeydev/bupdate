package main

import "testing"

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"1.0.0", "1.0.1", -1},
		{"1.0.1", "1.0.0", 1},
		{"0.11.0", "0.9.0", 1},
		{"v1.2.3", "1.2.3", 0},
		{"1.2", "1.2.0", 0},
		{"1.2.3", "1.2", 1},
		{"2.0.0", "10.0.0", -1},
		{"1.0.2-sgx", "1.0.2", 1}, // variant suffix ranks as newer, not suppressed as up-to-date
		{"1.0.2", "1.0.2-sgx", -1},
		{"1.0.2-sgx", "1.0.2-shx", -1}, // differing suffixes compared lexicographically
		{"", "1.0.0", -1},              // unparseable sorts before parseable via string compare
		{"foo", "bar", 1},              // both unparseable: lowercase string compare
	}
	for _, c := range cases {
		if got := CompareVersions(c.a, c.b); got != c.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestParseVersion(t *testing.T) {
	v := ParseVersion("v1.0.2-sgx")
	if !v.OK {
		t.Fatal("expected parseable")
	}
	if len(v.Nums) != 3 || v.Nums[0] != 1 || v.Nums[1] != 0 || v.Nums[2] != 2 {
		t.Errorf("nums = %v", v.Nums)
	}
	if v.PreRel != "sgx" {
		t.Errorf("prerelease = %q", v.PreRel)
	}
	if ParseVersion("nightly").OK {
		t.Error("expected unparseable")
	}
}
