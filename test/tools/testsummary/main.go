// Command testsummary aggregates a `go test -json` stream into
// executed/passed/failed/skipped counts, appends a Markdown summary (for
// example to $GITHUB_STEP_SUMMARY) and enforces the gate policy:
//
//   - any failed test, failed package or test without a final result
//     (crash, timeout) always fails the gate;
//   - with -required, the gate also fails when no test executed or any test
//     was skipped, so a run made only of skips can never pass.
//
// Usage:
//
//	go test -json ./... > results.json
//	go run ./test/tools/testsummary -required -summary "$GITHUB_STEP_SUMMARY" < results.json
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

// event is the subset of a `go test -json` (test2json) event used here.
type event struct {
	Action  string `json:"Action"`
	Package string `json:"Package"`
	Test    string `json:"Test"`
}

// test2json actions that carry a test's result.
const (
	actionRun  = "run"
	actionPass = "pass"
	actionFail = "fail"
	actionSkip = "skip"
)

// Counts is the aggregated result of a test run.
type Counts struct {
	// Executed counts tests that ran to a pass or fail verdict. Skipped
	// tests are not executed.
	Executed int
	Passed   int
	Failed   int
	Skipped  int
	// Incomplete lists tests that started but never reported a result.
	Incomplete []string
	// FailedPackages lists packages whose run failed (build failure, panic,
	// timeout, failing TestMain), independent of individual test results.
	FailedPackages []string
	// SkippedTests lists skipped tests, for the summary.
	SkippedTests []string
	// FailedTests lists failed tests, for the summary.
	FailedTests []string
}

// Summarize reads a `go test -json` stream. Lines that are not JSON events
// are rejected: the stream must be exactly what `go test -json` wrote, so a
// corrupted or truncated input fails closed instead of being half-counted.
func Summarize(r io.Reader) (Counts, error) {
	type key struct{ pkg, test string }
	final := map[key]string{}
	var order []key
	var failedPkgs []string

	sc := bufio.NewScanner(r)
	// Output events can carry long lines.
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	line := 0
	for sc.Scan() {
		line++
		raw := strings.TrimSpace(sc.Text())
		if raw == "" {
			continue
		}
		var ev event
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			return Counts{}, fmt.Errorf("line %d is not a go test -json event: %w", line, err)
		}
		if ev.Action == "" {
			return Counts{}, fmt.Errorf("line %d has no Action field", line)
		}
		if ev.Test == "" {
			if ev.Action == actionFail {
				failedPkgs = append(failedPkgs, ev.Package)
			}
			continue
		}
		k := key{ev.Package, ev.Test}
		switch ev.Action {
		case actionRun, actionPass, actionFail, actionSkip:
			if _, seen := final[k]; !seen {
				order = append(order, k)
			}
			final[k] = ev.Action
		}
	}
	if err := sc.Err(); err != nil {
		return Counts{}, fmt.Errorf("reading test events: %w", err)
	}

	var c Counts
	for _, k := range order {
		name := k.pkg + "." + k.test
		switch final[k] {
		case actionPass:
			c.Executed++
			c.Passed++
		case actionFail:
			c.Executed++
			c.Failed++
			c.FailedTests = append(c.FailedTests, name)
		case actionSkip:
			c.Skipped++
			c.SkippedTests = append(c.SkippedTests, name)
		default:
			// Started but never finished: the binary crashed or timed out.
			c.Incomplete = append(c.Incomplete, name)
		}
	}
	sort.Strings(failedPkgs)
	c.FailedPackages = failedPkgs
	return c, nil
}

// Violations returns the reasons the gate fails; empty means it passes.
func Violations(c Counts, required bool) []string {
	var v []string
	if c.Failed > 0 {
		v = append(v, fmt.Sprintf("%d test(s) failed", c.Failed))
	}
	if len(c.Incomplete) > 0 {
		v = append(v, fmt.Sprintf("%d test(s) started but never reported a result", len(c.Incomplete)))
	}
	if len(c.FailedPackages) > 0 {
		v = append(v, fmt.Sprintf("%d package(s) failed", len(c.FailedPackages)))
	}
	if required {
		if c.Executed == 0 {
			v = append(v, "required mode: no test executed")
		}
		if c.Skipped > 0 {
			v = append(v, fmt.Sprintf("required mode: %d test(s) skipped", c.Skipped))
		}
	}
	return v
}

// WriteMarkdown renders the summary table and any violations.
func WriteMarkdown(w io.Writer, title string, c Counts, required bool, violations []string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "## %s\n\n", title)
	fmt.Fprintf(&b, "| Executed | Passed | Failed | Skipped | Required mode |\n")
	fmt.Fprintf(&b, "|---:|---:|---:|---:|:---|\n")
	fmt.Fprintf(&b, "| %d | %d | %d | %d | %t |\n\n", c.Executed, c.Passed, c.Failed, c.Skipped, required)
	writeList(&b, "Failed tests", c.FailedTests)
	writeList(&b, "Tests without a result", c.Incomplete)
	writeList(&b, "Failed packages", c.FailedPackages)
	writeList(&b, "Skipped tests", c.SkippedTests)
	if len(violations) == 0 {
		b.WriteString("**Result: PASS**\n")
	} else {
		b.WriteString("**Result: FAIL**\n\n")
		for _, v := range violations {
			fmt.Fprintf(&b, "- %s\n", v)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func writeList(b *strings.Builder, heading string, items []string) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(b, "%s:\n\n", heading)
	for _, it := range items {
		fmt.Fprintf(b, "- `%s`\n", it)
	}
	b.WriteString("\n")
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("testsummary", flag.ContinueOnError)
	fs.SetOutput(stderr)
	required := fs.Bool("required", false, "fail when no test executed or any test was skipped")
	input := fs.String("input", "", "go test -json file to read (default: stdin)")
	summary := fs.String("summary", "", "file to append the Markdown summary to (e.g. $GITHUB_STEP_SUMMARY)")
	title := fs.String("title", "Test results", "summary heading")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	errorf := func(format string, a ...any) {
		_, _ = fmt.Fprintf(stderr, "testsummary: "+format+"\n", a...)
	}

	in := stdin
	if *input != "" {
		f, err := os.Open(*input) // #nosec G304 -- input path is supplied by the CI step invoking this tool
		if err != nil {
			errorf("%v", err)
			return 2
		}
		defer f.Close()
		in = f
	}

	c, err := Summarize(in)
	if err != nil {
		errorf("%v", err)
		return 2
	}
	violations := Violations(c, *required)

	outputs := []io.Writer{stdout}
	if *summary != "" {
		f, err := os.OpenFile(*summary, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644) // #nosec G302 G304 -- the step summary path is provided by CI and is not secret
		if err != nil {
			errorf("%v", err)
			return 2
		}
		defer f.Close()
		outputs = append(outputs, f)
	}
	for _, w := range outputs {
		if err := WriteMarkdown(w, *title, c, *required, violations); err != nil {
			errorf("writing summary: %v", err)
			return 2
		}
	}
	if len(violations) > 0 {
		errorf("gate failed: %s", strings.Join(violations, "; "))
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
