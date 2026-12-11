package repo

import (
	"errors"
	"strings"
	"testing"
)

func TestParseLevel(t *testing.T) {
	for in, want := range map[string]Level{"read": LevelRead, "write": LevelWrite, "maintain": LevelMaintain} {
		if got, err := ParseLevel(in); got != want || err != nil {
			t.Errorf("ParseLevel(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "Write", "admin", "owner", " read"} {
		if _, err := ParseLevel(in); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("ParseLevel(%q) error = %v, want invalid", in, err)
		}
	}
}

func TestPushAccessAllows(t *testing.T) {
	tests := []struct {
		access                PushAccess
		read, write, maintain bool
	}{
		{PushNobody, false, false, false},
		{PushMaintain, false, false, true},
		{PushWrite, false, true, true},
		{"", false, false, false},
	}
	for _, tt := range tests {
		got := [3]bool{tt.access.Allows(LevelRead), tt.access.Allows(LevelWrite), tt.access.Allows(LevelMaintain)}
		if want := [3]bool{tt.read, tt.write, tt.maintain}; got != want {
			t.Errorf("%q allows read, write, maintain = %v, want %v", tt.access, got, want)
		}
	}
}

func TestBranchProtectionValidate(t *testing.T) {
	valid := BranchProtection{Branch: "release/1.x", PushAccess: PushNobody, MergeAccess: MergeWrite, RequiredApprovals: MaxRequiredApprovals}
	if err := valid.validate(); err != nil {
		t.Fatalf("validate(%+v) = %v, want nil", valid, err)
	}
	tests := []struct {
		name   string
		change func(*BranchProtection)
		field  string
	}{
		{"empty branch", func(p *BranchProtection) { p.Branch = "" }, "branch"},
		{"invalid branch", func(p *BranchProtection) { p.Branch = "a..b" }, "branch"},
		{"branch too long", func(p *BranchProtection) { p.Branch = strings.Repeat("b", 256) }, "branch"},
		{"push access unset", func(p *BranchProtection) { p.PushAccess = "" }, "push_access"},
		{"push access unknown", func(p *BranchProtection) { p.PushAccess = "admin" }, "push_access"},
		{"merge access unset", func(p *BranchProtection) { p.MergeAccess = "" }, "merge_access"},
		{"merge access nobody", func(p *BranchProtection) { p.MergeAccess = "nobody" }, "merge_access"},
		{"approvals below 0", func(p *BranchProtection) { p.RequiredApprovals = -1 }, "required_approvals"},
		{"approvals above 10", func(p *BranchProtection) { p.RequiredApprovals = MaxRequiredApprovals + 1 }, "required_approvals"},
	}
	for _, tt := range tests {
		p := valid
		tt.change(&p)
		var v *ValidationError
		if err := p.validate(); !errors.As(err, &v) || v.Field != tt.field {
			t.Errorf("%s: validate() = %v, want an error for %s", tt.name, err, tt.field)
		}
	}
}
