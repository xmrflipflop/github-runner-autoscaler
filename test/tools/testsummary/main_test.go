package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Fixtures are abbreviated real `go test -json` streams.
const (
	allPass = `{"Action":"start","Package":"example/it"}
{"Action":"run","Package":"example/it","Test":"TestA"}
{"Action":"output","Package":"example/it","Test":"TestA","Output":"=== RUN   TestA\n"}
{"Action":"pass","Package":"example/it","Test":"TestA","Elapsed":0.1}
{"Action":"run","Package":"example/it","Test":"TestB"}
{"Action":"run","Package":"example/it","Test":"TestB/sub"}
{"Action":"pass","Package":"example/it","Test":"TestB/sub","Elapsed":0}
{"Action":"pass","Package":"example/it","Test":"TestB","Elapsed":0}
{"Action":"pass","Package":"example/it","Elapsed":0.2}
`
	withSkip = `{"Action":"run","Package":"example/it","Test":"TestA"}
{"Action":"pass","Package":"example/it","Test":"TestA"}
{"Action":"run","Package":"example/it","Test":"TestB"}
{"Action":"output","Package":"example/it","Test":"TestB","Output":"    fixture_test.go:1: Docker daemon is unreachable\n"}
{"Action":"skip","Package":"example/it","Test":"TestB"}
{"Action":"pass","Package":"example/it"}
`
	allSkipped = `{"Action":"run","Package":"example/it","Test":"TestA"}
{"Action":"skip","Package":"example/it","Test":"TestA"}
{"Action":"run","Package":"example/it","Test":"TestB"}
{"Action":"skip","Package":"example/it","Test":"TestB"}
{"Action":"pass","Package":"example/it"}
`
	withFail = `{"Action":"run","Package":"example/it","Test":"TestA"}
{"Action":"fail","Package":"example/it","Test":"TestA"}
{"Action":"fail","Package":"example/it"}
`
	noTests = `{"Action":"start","Package":"example/it"}
{"Action":"output","Package":"example/it","Output":"?   \texample/it\t[no test files]\n"}
{"Action":"skip","Package":"example/it"}
`
	// The binary panicked/timed out: TestB never reports a result.
	crashed = `{"Action":"run","Package":"example/it","Test":"TestA"}
{"Action":"pass","Package":"example/it","Test":"TestA"}
{"Action":"run","Package":"example/it","Test":"TestB"}
{"Action":"output","Package":"example/it","Test":"TestB","Output":"panic: test timed out after 15m0s\n"}
{"Action":"fail","Package":"example/it"}
`
	buildFailed = `{"ImportPath":"example/it","Action":"build-output","Output":"# example/it\n"}
{"ImportPath":"example/it","Action":"build-fail"}
{"Action":"start","Package":"example/it"}
{"Action":"output","Package":"example/it","Output":"FAIL\texample/it [build failed]\n"}
{"Action":"fail","Package":"example/it","FailedBuild":"example/it"}
`
)

func TestSummarizeCounts(t *testing.T) {
	tests := []struct {
		name                              string
		in                                string
		executed, passed, failed, skipped int
		incomplete, failedPkgs            int
		passOptional, passRequired        bool
	}{
		{"all pass incl. subtests", allPass, 3, 3, 0, 0, 0, 0, true, true},
		{"one skip", withSkip, 1, 1, 0, 1, 0, 0, true, false},
		{"all skipped", allSkipped, 0, 0, 0, 2, 0, 0, true, false},
		{"failure", withFail, 1, 0, 1, 0, 0, 1, false, false},
		{"no tests at all", noTests, 0, 0, 0, 0, 0, 0, true, false},
		{"empty stream", "", 0, 0, 0, 0, 0, 0, true, false},
		{"crash leaves a test without result", crashed, 1, 1, 0, 0, 1, 1, false, false},
		{"build failure", buildFailed, 0, 0, 0, 0, 0, 1, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := Summarize(strings.NewReader(tt.in))
			if err != nil {
				t.Fatalf("Summarize: %v", err)
			}
			if c.Executed != tt.executed || c.Passed != tt.passed || c.Failed != tt.failed || c.Skipped != tt.skipped {
				t.Errorf("counts executed/passed/failed/skipped = %d/%d/%d/%d, want %d/%d/%d/%d",
					c.Executed, c.Passed, c.Failed, c.Skipped, tt.executed, tt.passed, tt.failed, tt.skipped)
			}
			if len(c.Incomplete) != tt.incomplete {
				t.Errorf("incomplete = %v, want %d", c.Incomplete, tt.incomplete)
			}
			if len(c.FailedPackages) != tt.failedPkgs {
				t.Errorf("failed packages = %v, want %d", c.FailedPackages, tt.failedPkgs)
			}
			if got := len(Violations(c, false)) == 0; got != tt.passOptional {
				t.Errorf("optional gate pass = %t, want %t (violations %v)", got, tt.passOptional, Violations(c, false))
			}
			if got := len(Violations(c, true)) == 0; got != tt.passRequired {
				t.Errorf("required gate pass = %t, want %t (violations %v)", got, tt.passRequired, Violations(c, true))
			}
		})
	}
}

func TestSummarizeRejectsNonJSON(t *testing.T) {
	in := allPass + "FAIL\texample/it [setup failed]\n"
	if _, err := Summarize(strings.NewReader(in)); err == nil {
		t.Fatal("Summarize accepted a non-JSON line")
	}
	if _, err := Summarize(strings.NewReader(`{"Package":"x"}` + "\n")); err == nil {
		t.Fatal("Summarize accepted an event without Action")
	}
}

func TestRunWritesSummaryAndExitCode(t *testing.T) {
	dir := t.TempDir()
	summary := filepath.Join(dir, "summary.md")
	if err := os.WriteFile(summary, []byte("existing\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"-required", "-summary", summary, "-title", "Integration"}, strings.NewReader(withSkip), &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1 (stderr: %s)", code, stderr.String())
	}
	got, err := os.ReadFile(summary) // #nosec G304 -- test-owned temporary file
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"existing\n## Integration", // appended, not truncated
		"| 1 | 1 | 0 | 1 | true |",
		"`example/it.TestB`",
		"required mode: 1 test(s) skipped",
		"**Result: FAIL**",
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("summary missing %q:\n%s", want, got)
		}
	}
	if !strings.Contains(stdout.String(), "## Integration") {
		t.Errorf("summary not echoed to stdout: %s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"-required"}, strings.NewReader(allPass), &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "**Result: PASS**") {
		t.Errorf("stdout = %s, want PASS", stdout.String())
	}

	if code := run([]string{"-input", filepath.Join(dir, "missing.json")}, strings.NewReader(""), &stdout, &stderr); code != 2 {
		t.Fatalf("missing input exit code = %d, want 2", code)
	}
	if code := run(nil, strings.NewReader("not json\n"), &stdout, &stderr); code != 2 {
		t.Fatalf("malformed input exit code = %d, want 2", code)
	}
}
