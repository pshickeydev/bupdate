package main

import (
	"regexp"
	"strconv"
	"strings"
)

// Loose semver-ish version parsing. Game Bub core versions in the wild include
// "1.0.2-sgx", "0.11.0", "v0.2.0" (tags), and occasionally non-numeric forms.
// We parse leading numeric components, compare them, and fall back to string
// comparison when parsing fails or numbers tie.

var versionNumRe = regexp.MustCompile(`^\d+(?:\.\d+)*`)

// Version is a parsed version: numeric components plus the original string.
type Version struct {
	Raw    string
	Norm   string // Raw with v-prefix/whitespace stripped; used for tie-breaks
	Nums   []int
	OK     bool   // true if at least one numeric component parsed
	PreRel string // trailing non-numeric remainder (e.g. "sgx" in "1.0.2-sgx")
}

// ParseVersion extracts a comparable version from a string like "v1.0.2-sgx".
func ParseVersion(s string) Version {
	v := Version{Raw: s}
	t := strings.TrimSpace(s)
	t = strings.TrimPrefix(t, "v")
	t = strings.TrimPrefix(t, "V")
	v.Norm = t
	if m := versionNumRe.FindString(t); m != "" {
		v.OK = true
		for _, part := range strings.Split(m, ".") {
			n, err := strconv.Atoi(part)
			if err != nil {
				v.OK = false
				break
			}
			v.Nums = append(v.Nums, n)
		}
		rest := t[len(m):]
		v.PreRel = strings.TrimLeft(rest, "-+")
	}
	return v
}

// CompareVersions returns -1, 0, or 1. Unparseable versions compare as equal
// to everything except via their raw strings (callers fall back to dates).
func CompareVersions(a, b string) int {
	va, vb := ParseVersion(a), ParseVersion(b)
	if !va.OK || !vb.OK {
		return strings.Compare(strings.ToLower(va.Raw), strings.ToLower(vb.Raw))
	}
	na, nb := len(va.Nums), len(vb.Nums)
	n := na
	if nb > n {
		n = nb
	}
	for i := range n {
		var x, y int
		if i < na {
			x = va.Nums[i]
		}
		if i < nb {
			y = vb.Nums[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	// Numeric parts equal.
	//
	// Suffixes like "-sgx" are variant build labels in this ecosystem (PcEngine
	// ships 1.0.2-sgx under tag 1.0.2), not semver prereleases. A suffixed build
	// must rank as a change, not be suppressed as "already installed": if one
	// side has a suffix and the other doesn't, the suffixed side is newer.
	if va.PreRel != vb.PreRel {
		if va.PreRel == "" {
			return -1 // unsuffixed is older than suffixed
		}
		if vb.PreRel == "" {
			return 1
		}
		return strings.Compare(va.PreRel, vb.PreRel)
	}
	// Same numerics and same suffix: formatting variants ("v1.2.3" vs "1.2.3",
	// "1.2" vs "1.2.0") are the same version.
	return 0
}
