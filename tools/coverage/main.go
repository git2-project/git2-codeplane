// Command coverage reads a Go coverage profile and prints the statement
// coverage of each package and in total, as a Markdown table. It exits
// with status 1 when the total is below -min (NFR-29: 60%).
//
// Usage:
//
//	go run ./tools/coverage -min 60 coverage.out
//
// When GITHUB_STEP_SUMMARY is set (GitHub Actions), the table is also
// appended to the job summary.
//
// A profile written with -coverpkg holds each block once per test binary
// that ran. A block counts as covered when any of them covered it, and its
// statements are counted once.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
)

func main() {
	minimum := flag.Float64("min", 0, "fail when the total coverage is below this percentage")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: coverage [-min percent] <coverage profile>")
		os.Exit(2)
	}
	os.Exit(run(flag.Arg(0), *minimum, os.Stdout, os.Stderr, os.Getenv("GITHUB_STEP_SUMMARY")))
}

// run reports on profile to out, and errors to errOut, and returns the exit
// code.
func run(profile string, minimum float64, out, errOut io.Writer, summaryPath string) int {
	f, err := os.Open(profile) //nolint:gosec // G304: the profile named on the command line.
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "coverage:", err)
		return 2
	}
	defer f.Close()

	report, err := parse(f)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "coverage:", err)
		return 2
	}
	table := report.markdown(minimum)
	_, _ = io.WriteString(out, table)
	if summaryPath != "" {
		if err := appendFile(summaryPath, table); err != nil {
			_, _ = fmt.Fprintln(errOut, "coverage: write the job summary:", err)
		}
	}
	if report.total.percent() < minimum {
		_, _ = fmt.Fprintf(errOut, "coverage: %.1f%% is below the minimum of %.1f%%\n", report.total.percent(), minimum)
		return 1
	}
	return 0
}

// counts are the statements of a package or of the total.
type counts struct {
	statements, covered int
}

func (c counts) percent() float64 {
	if c.statements == 0 {
		return 100
	}
	return 100 * float64(c.covered) / float64(c.statements)
}

// report is a parsed profile.
type report struct {
	packages map[string]counts
	total    counts
}

// block is one entry of a profile, without its count.
type block struct {
	file, position string
}

// parse reads a profile: a "mode:" line, then one line per block,
// "<file>:<start>,<end> <statements> <count>".
func parse(r io.Reader) (report, error) {
	statements := map[block]int{}
	covered := map[block]bool{}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	first := true
	for scanner.Scan() {
		line := scanner.Text()
		if first {
			if !strings.HasPrefix(line, "mode: ") {
				return report{}, errors.New("not a coverage profile: no mode line")
			}
			first = false
			continue
		}
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return report{}, fmt.Errorf("unexpected line in the profile: %q", line)
		}
		colon := strings.LastIndex(fields[0], ":")
		if colon < 0 {
			return report{}, fmt.Errorf("unexpected line in the profile: %q", line)
		}
		n, err1 := strconv.Atoi(fields[1])
		count, err2 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil {
			return report{}, fmt.Errorf("unexpected line in the profile: %q", line)
		}
		b := block{file: fields[0][:colon], position: fields[0][colon+1:]}
		statements[b] = n
		if count > 0 {
			covered[b] = true
		}
	}
	if err := scanner.Err(); err != nil {
		return report{}, err
	}
	if first {
		return report{}, errors.New("empty coverage profile")
	}

	rep := report{packages: map[string]counts{}}
	for b, n := range statements {
		pkg := path.Dir(b.file)
		c := rep.packages[pkg]
		c.statements += n
		rep.total.statements += n
		if covered[b] {
			c.covered += n
			rep.total.covered += n
		}
		rep.packages[pkg] = c
	}
	return rep, nil
}

// markdown returns the report as a table, packages by name, then the total
// against the minimum.
func (r report) markdown(minimum float64) string {
	names := make([]string, 0, len(r.packages))
	for name := range r.packages {
		names = append(names, name)
	}
	sort.Strings(names)

	// Module-relative names read better than full import paths.
	prefix := commonPrefix(names)
	var b strings.Builder
	b.WriteString("### Test coverage\n\n| Package | Statements | Coverage |\n|---|---:|---:|\n")
	for _, name := range names {
		c := r.packages[name]
		short := strings.TrimPrefix(name, prefix)
		if short == "" {
			short = name
		}
		fmt.Fprintf(&b, "| `%s` | %d | %.1f%% |\n", short, c.statements, c.percent())
	}
	verdict := "meets"
	if r.total.percent() < minimum {
		verdict = "is below"
	}
	fmt.Fprintf(&b, "| **total** | %d | **%.1f%%** |\n\nThe total %s the minimum of %.0f%% (NFR-29).\n",
		r.total.statements, r.total.percent(), verdict, minimum)
	return b.String()
}

// commonPrefix returns the longest prefix ending in "/" that all names
// share.
func commonPrefix(names []string) string {
	if len(names) == 0 {
		return ""
	}
	p := names[0]
	for _, n := range names[1:] {
		for !strings.HasPrefix(n, p) {
			p = p[:len(p)-1]
		}
	}
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i+1]
	}
	return ""
}

func appendFile(name, content string) error {
	f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: the file GitHub Actions names.
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}
