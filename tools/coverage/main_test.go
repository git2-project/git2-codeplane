package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A profile as `go test -coverpkg` writes it: block a.go:1 appears in two
// test binaries, covered by one of them only.
const profile = `mode: atomic
example.com/m/x/a.go:1.1,2.2 3 0
example.com/m/x/a.go:3.1,4.2 1 0
example.com/m/y/b.go:1.1,2.2 4 2
example.com/m/x/a.go:1.1,2.2 3 5
example.com/m/x/a.go:3.1,4.2 1 0
`

func TestParse(t *testing.T) {
	r, err := parse(strings.NewReader(profile))
	if err != nil {
		t.Fatal(err)
	}
	if r.total != (counts{statements: 8, covered: 7}) {
		t.Errorf("total = %+v, want 7 of 8 statements", r.total)
	}
	if x := r.packages["example.com/m/x"]; x != (counts{statements: 4, covered: 3}) {
		t.Errorf("package x = %+v, want 3 of 4", x)
	}
	if y := r.packages["example.com/m/y"]; y != (counts{statements: 4, covered: 4}) {
		t.Errorf("package y = %+v, want 4 of 4", y)
	}
}

func TestParseRejects(t *testing.T) {
	for _, bad := range []string{
		"", "a.go:1.1,2.2 3 0\n", "mode: set\nnonsense\n", "mode: set\na.go:1.1,2.2 x 0\n",
		"mode: set\n   \n",                // only spaces: no fields at all
		"mode: set\na.go 3 0\n",           // no position
		"mode: set\na.go:1.1,2.2 3 0 9\n", // a field too many
	} {
		if _, err := parse(strings.NewReader(bad)); err == nil {
			t.Errorf("parse(%q) error = nil", bad)
		}
	}
}

func TestRun(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "coverage.out")
	if err := os.WriteFile(path, []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	summary := filepath.Join(dir, "summary.md")

	var out bytes.Buffer
	if code := run(path, 60, &out, io.Discard, summary); code != 0 {
		t.Errorf("run(min 60) = %d, want 0 for 87.5%%", code)
	}
	for _, want := range []string{"| `x` | 4 | 75.0% |", "| `y` | 4 | 100.0% |", "| **total** | 8 | **87.5%** |", "meets the minimum of 60%"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	got, err := os.ReadFile(summary) //nolint:gosec // G304: the test's own file.
	if err != nil || string(got) != out.String() {
		t.Errorf("job summary = %q (error %v), want the table", got, err)
	}

	out.Reset()
	if code := run(path, 90, &out, io.Discard, ""); code != 1 {
		t.Errorf("run(min 90) = %d, want 1 for 87.5%%", code)
	}
	if !strings.Contains(out.String(), "is below the minimum of 90%") {
		t.Errorf("output = %q, want it to say the total is below", out.String())
	}
	if code := run(filepath.Join(dir, "missing.out"), 60, &out, io.Discard, ""); code != 2 {
		t.Errorf("run(missing profile) = %d, want 2", code)
	}
}
