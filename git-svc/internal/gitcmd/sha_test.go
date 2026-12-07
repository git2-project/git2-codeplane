package gitcmd

import (
	"strings"
	"testing"
)

func TestIsFullSHA(t *testing.T) {
	for _, tc := range []struct {
		s    string
		want bool
	}{
		{"0123456789abcdef0123456789abcdef01234567", true},
		{strings.Repeat("0", 40), true},
		{"", false},
		{"0123456", false},
		{strings.Repeat("a", 39), false},
		{strings.Repeat("a", 41), false},
		{strings.Repeat("a", 64), false}, // SHA-256: git-svc uses SHA-1 only
		{"0123456789ABCDEF0123456789abcdef01234567", false},
		{"0123456789abcdef0123456789abcdef0123456g", false},
		{"-123456789abcdef0123456789abcdef01234567", false},
	} {
		if got := IsFullSHA(tc.s); got != tc.want {
			t.Errorf("IsFullSHA(%q) = %v, want %v", tc.s, got, tc.want)
		}
	}
}
