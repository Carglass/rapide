// Package e2e runs the rapide binary against fakesut, the service in
// ../fakesut, with and without bug switches, and compares the terminal output
// with golden files. Run `go test ./e2e -update` to rewrite them after an
// intended change, and review the diff.
package e2e_test

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Carglass/rapide/internal/report"
)

var update = flag.Bool("update", false, "rewrite the golden files")

var (
	rapideBin  string
	fakesutBin string
	repoRoot   string
)

func TestMain(m *testing.M) {
	flag.Parse()
	code, err := setup(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(code)
}

func setup(m *testing.M) (int, error) {
	root, err := filepath.Abs("..")
	if err != nil {
		return 0, err
	}
	repoRoot = root
	dir, err := os.MkdirTemp("", "rapide-e2e-")
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	rapideBin = filepath.Join(dir, "rapide")
	build := exec.CommandContext(context.Background(), "go", "build", "-o", rapideBin, "./cmd/rapide")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		return 0, fmt.Errorf("building rapide: %w\n%s", err, out)
	}
	// Warm the build cache for fakesut, its project capability, and its mock participant.
	fakesutBin = filepath.Join(dir, "fakesut")
	fakesutDir := filepath.Join(root, "fakesut")
	for _, pkg := range []struct{ name, target string }{
		{"fakesut", "."},
		{"receipt", "./.rapide/cap/receipt"},
		{"webhook", "./.rapide/mock/webhook"},
	} {
		warm := exec.CommandContext(context.Background(), "go", "build", "-o", filepath.Join(dir, pkg.name), pkg.target)
		warm.Dir = fakesutDir
		if out, err := warm.CombinedOutput(); err != nil {
			return 0, fmt.Errorf("building %s: %w\n%s", pkg.name, err, out)
		}
	}
	return m.Run(), nil
}

type result struct {
	code   int
	stdout string
	stderr string
	outDir string
}

// rapide runs the binary in dir (default fakesut) with a fixed seed.
func rapideIn(t *testing.T, dir string, env []string, cmd string, args ...string) result {
	t.Helper()
	outDir := t.TempDir()
	var full []string
	switch cmd {
	case "run", "prove":
		full = append([]string{cmd, "--seed", "1", "--out", outDir}, args...)
	default:
		full = append([]string{cmd}, args...)
	}
	c := exec.CommandContext(t.Context(), rapideBin, full...)
	c.Dir = dir
	c.Env = append(os.Environ(), env...)
	var outBuf, errBuf strings.Builder
	c.Stdout = &outBuf
	c.Stderr = &errBuf
	err := c.Run()
	code := 0
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatalf("running rapide: %v", err)
	}
	return result{code: code, stdout: outBuf.String(), stderr: errBuf.String(), outDir: outDir}
}

func rapide(t *testing.T, env []string, cmd string, args ...string) result {
	t.Helper()
	return rapideIn(t, filepath.Join(repoRoot, "fakesut"), env, cmd, args...)
}

func (r result) report(t *testing.T) *report.Report {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(r.outDir, "latest", "report.json"))
	if err != nil {
		t.Fatalf("reading report.json: %v", err)
	}
	var rep report.Report
	if err := json.Unmarshal(data, &rep); err != nil {
		t.Fatalf("parsing report.json: %v", err)
	}
	return &rep
}

var normalizers = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`(?m)^rapide \S+ ·`), "rapide <version> ·"},
	{regexp.MustCompile(`\d{8}-\d{6}-[0-9a-f]{4}`), "<run>"},
	{regexp.MustCompile(`127\.0\.0\.1:\d+`), "127.0.0.1:<port>"},
	{regexp.MustCompile(`\(\d+(\.\d+)?m?s\)`), "(<time>)"},
	{regexp.MustCompile(`\bin \d+(\.\d+)?m?s\b`), "in <time>"},
	{regexp.MustCompile(`\(\d+ attempts\)`), "(<n> attempts)"},
}

func normalize(s, outDir string) string {
	s = strings.ReplaceAll(s, outDir, "<out>")
	s = strings.ReplaceAll(s, repoRoot, "<repo>")
	for _, n := range normalizers {
		s = n.re.ReplaceAllString(s, n.with)
	}
	return s
}

func golden(t *testing.T, name string, r result) {
	t.Helper()
	got := normalize(r.stdout, r.outDir)
	path := filepath.Join("testdata", name+".golden")
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test ./e2e -update to create it)", err)
	}
	if got != string(want) {
		t.Errorf("output differs from %s (go test ./e2e -update rewrites it):\n--- want\n%s\n--- got\n%s", path, want, got)
	}
}

func TestHealthyServicePasses(t *testing.T) {
	t.Parallel()
	r := rapide(t, nil, "run")
	if r.code != 0 {
		t.Fatalf("exit code %d, want 0:\n%s", r.code, r.stdout)
	}
	golden(t, "pass", r)
	rep := r.report(t)
	if rep.Status != report.Passed || rep.Summary.Passed != 12 || rep.Summary.Failed != 0 {
		t.Errorf("report: status %s, summary %+v", rep.Status, rep.Summary)
	}
	if rep.Summary.Assertions == 0 {
		t.Errorf("expected non-zero assertion count in report summary")
	}
	if rep.Provenance == nil || rep.Provenance.VerifierHash == "" || rep.Provenance.Capabilities["receipt"].ManifestHash == "" {
		t.Errorf("expected verifier and capability provenance hashes, got %+v", rep.Provenance)
	}
	if len(rep.Participants) != 2 {
		t.Errorf("expected 2 managed participants (webhook_sink + sut), got %d", len(rep.Participants))
	}
	if len(rep.Coverage) == 0 {
		t.Errorf("expected observed surface coverage in report")
	}
	var suites struct {
		Tests    int `xml:"tests,attr"`
		Failures int `xml:"failures,attr"`
	}
	data, err := os.ReadFile(filepath.Join(r.outDir, "latest", "junit.xml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := xml.Unmarshal(data, &suites); err != nil || suites.Tests != 12 || suites.Failures != 0 {
		t.Errorf("junit.xml: %+v %v", suites, err)
	}
}

// Each bug switch must fail exactly the scenarios that observe the bug, with
// the explanation recorded in the golden file.
func TestBugsAreCaught(t *testing.T) {
	t.Parallel()
	for _, c := range bugCases() {
		t.Run(c.bug, func(t *testing.T) {
			t.Parallel()
			r := rapide(t, []string{"FAKESUT_BUGS=" + c.bug}, "run")
			if r.code != 1 {
				t.Fatalf("exit code %d, want 1:\n%s", r.code, r.stdout)
			}
			golden(t, "bug-"+c.bug, r)
			rep := r.report(t)
			var failed []string
			for _, s := range rep.Scenarios {
				if s.Status == report.Failed {
					failed = append(failed, s.Name)
				}
			}
			if strings.Join(failed, "|") != strings.Join(c.failed, "|") {
				t.Errorf("failed scenarios:\n got %q\nwant %q", failed, c.failed)
			}
			for _, s := range rep.Scenarios {
				if s.Status != report.Failed {
					continue
				}
				st := s.FailedStep()
				if st == nil || st.Error == nil || st.Error.Kind != "assertion" || len(st.Error.Mismatches) == 0 {
					t.Fatalf("first failure has no assertion with mismatches: %+v", st)
				}
				if got := st.Error.Mismatches[0].Path; got != c.path {
					t.Errorf("mismatch path %q, want %q", got, c.path)
				}
				break
			}
		})
	}
}

// A bug switch that no test turns on proves nothing. fakesut names its
// switches when it is given an unknown one.
func TestEveryBugSwitchIsProven(t *testing.T) {
	t.Parallel()
	c := exec.CommandContext(t.Context(), fakesutBin)
	c.Env = append(os.Environ(), "FAKESUT_BUGS=?")
	out, err := c.CombinedOutput()
	_, list, ok := strings.Cut(string(out), "known switches: ")
	if err == nil || !ok {
		t.Fatalf("fakesut did not list its switches: %v\n%s", err, out)
	}
	cases := bugCases()
	proven := make([]string, 0, len(cases)+1)
	proven = append(proven, "crash") // TestSUTThatCrashesStopsTheRun
	for _, bc := range cases {
		proven = append(proven, bc.bug)
	}
	slices.Sort(proven)
	if known := strings.Fields(list); !slices.Equal(known, proven) {
		t.Errorf("every fakesut bug switch needs a case in bugCases with its golden file:\n known %q\nproven %q", known, proven)
	}
}

type bugCase struct {
	bug    string
	failed []string // scenario names
	path   string   // path of the first mismatch of the first failure
}

func bugCases() []bugCase {
	return []bugCase{
		{"wrong-status", []string{
			"Matchers check the shape of a response",
			"A cancelled order emits no confirmation webhook",
			"A new order is pending with its total",
			"A cancelled order cannot be cancelled again",
			"Orders are listed per customer",
		}, "$.status"},
		{"wrong-total", []string{
			"Matchers check the shape of a response",
			"A signed binary order receipt is decoded and verified",
			"A new order is pending with its total",
		}, "$.body.total"},
		{"never-confirm", []string{
			"Order confirmation delivers a recorded outbound webhook",
			"An order is confirmed shortly after it is placed",
		}, "$.body.status"},
		{"cancel-twice", []string{"A cancelled order cannot be cancelled again"}, "$.body.error"},
		{"skip-auth", []string{"Orders need a signed-in customer"}, "$.status"},
		{"bad-receipt", []string{"A signed binary order receipt is decoded and verified"}, "$.signature_valid"},
		{"skip-webhook", []string{"Order confirmation delivers a recorded outbound webhook"}, "$.calls"},
	}
}

// fakesut's description lists the variables it inherits, so a setting in the
// caller's environment that would fail a scenario does not reach it.
func TestCallerEnvironmentStaysOut(t *testing.T) {
	t.Parallel()
	r := rapide(t, []string{"FAKESUT_CONFIRM=1h"}, "run")
	if r.code != 0 {
		t.Fatalf("exit code %d, want 0:\n%s", r.code, r.stdout)
	}
	golden(t, "pass", r)
}

func TestSUTThatCrashesStopsTheRun(t *testing.T) {
	t.Parallel()
	r := rapide(t, []string{"FAKESUT_BUGS=crash"}, "run")
	if r.code != 3 {
		t.Fatalf("exit code %d, want 3:\n%s", r.code, r.stdout)
	}
	golden(t, "crash", r)
	rep := r.report(t)
	if rep.Error == nil || rep.Error.Kind != "sut" || len(rep.Error.SUTLog) == 0 {
		t.Errorf("report error: %+v", rep.Error)
	}
}

func TestUndefinedStepsAreExplained(t *testing.T) {
	t.Parallel()
	r := rapide(t, nil, "check", filepath.Join(repoRoot, "e2e", "testdata", "features", "undefined.feature"))
	if r.code != 2 {
		t.Fatalf("exit code %d, want 2:\n%s", r.code, r.stdout)
	}
	golden(t, "undefined", r)
}

func TestConfigErrorsAreListed(t *testing.T) {
	t.Parallel()
	r := rapide(t, nil, "check", "--config", filepath.Join(repoRoot, "e2e", "testdata", "broken", ".rapide", "rapide.yaml"))
	if r.code != 2 {
		t.Fatalf("exit code %d, want 2:\n%s", r.code, r.stdout)
	}
	golden(t, "config-errors", r)
}

func TestVacuousThenFails(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(repoRoot, "e2e", "testdata", "vacuous")
	r := rapideIn(t, dir, nil, "run")
	if r.code != 1 {
		t.Fatalf("exit code %d, want 1:\n%s", r.code, r.stdout)
	}
	golden(t, "vacuous", r)
	rep := r.report(t)
	if st := rep.Scenarios[0].FailedStep(); st == nil || st.Error == nil || st.Error.Kind != "vacuous" {
		t.Fatalf("expected vacuous error kind, got %+v", st)
	}
}

func TestCheckResolvesEveryStep(t *testing.T) {
	t.Parallel()
	r := rapide(t, nil, "check")
	if r.code != 0 || !strings.HasPrefix(r.stdout, "OK  12 scenarios") {
		t.Fatalf("exit code %d:\n%s", r.code, r.stdout)
	}
}

func TestConfigWithoutScenarios(t *testing.T) {
	t.Parallel()
	const valid = "version: 0\nsteps:\n  - then: it holds\n    do:\n      - expect.value: { value: 1, matches: 1 }\n"
	tests := []struct {
		name           string
		config         string
		featuresFolder bool
		args           []string
		code           int
		want           string
	}{
		{"check without a features folder", valid, false, []string{"check"}, 0, "OK  config is valid, no scenarios yet"},
		{"check with an empty features folder", valid, true, []string{"check"}, 0, "OK  config is valid, no scenarios yet"},
		{"check still reports a broken config", "version: 0\nstepz: []\n", false, []string{"check"}, 2, "CONFIG ERROR"},
		{"check with a filter that selects nothing", valid, true, []string{"check", "--tags", "@typo"}, 2, "no scenarios to run"},
		{"check with a path that holds nothing", valid, true, []string{"check", ".rapide/features"}, 2, "no scenarios to run"},
		{"run never passes without scenarios", valid, false, []string{"run"}, 2, "no scenarios to run"},
		{"prove never passes without scenarios", valid, false, []string{"prove"}, 2, "no scenarios to run"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, ".rapide", "rapide.yaml"), tt.config)
			if tt.featuresFolder {
				mustWrite(t, filepath.Join(dir, ".rapide", "features", ".gitkeep"), "")
			}
			r := rapideIn(t, dir, nil, tt.args[0], tt.args[1:]...)
			if r.code != tt.code || !strings.Contains(r.stdout, tt.want) {
				t.Errorf("exit code %d, want %d with %q:\n%s", r.code, tt.code, tt.want, r.stdout)
			}
		})
	}
}

func TestLineSelectsOneScenario(t *testing.T) {
	t.Parallel()
	r := rapide(t, nil, "run", ".rapide/features/orders.feature:33")
	if r.code != 0 {
		t.Fatalf("exit code %d:\n%s", r.code, r.stdout)
	}
	rep := r.report(t)
	if len(rep.Scenarios) != 1 || rep.Scenarios[0].Line != 33 || !rep.Scenarios[0].Example {
		t.Fatalf("selected %+v", rep.Scenarios)
	}
}

func TestProveVerifiesSensitivityAndFaults(t *testing.T) {
	t.Parallel()
	r := rapide(t, nil, "prove")
	if r.code != 0 {
		t.Fatalf("exit code %d, want 0:\n%s", r.code, r.stdout)
	}
	for _, want := range []string{
		"PROVE  assertions:",
		"PROVE  fault wrong-total: CAUGHT",
		"PROVE  fault bad-receipt: CAUGHT",
		"PROVE  fault skip-webhook: CAUGHT",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("expected %q in prove output:\n%s", want, r.stdout)
		}
	}
}

// A fault that stops the SUT says nothing about the checks, so prove must not
// pass it, nor claim that the checks missed it, and must show what broke.
func TestProveExplainsFaultThatBreaksTheRun(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(repoRoot, "e2e", "testdata", "invalid-fault")
	r := rapideIn(t, dir, nil, "prove")
	if r.code != 1 {
		t.Fatalf("exit code %d, want 1:\n%s", r.code, r.stdout)
	}
	golden(t, "invalid-fault", r)
}

// One broken capability is one problem, however many steps use it. Problems
// that are not its fault are still listed.
func TestBrokenCapabilityIsReportedOnce(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(repoRoot, "e2e", "testdata", "broken-capability")
	r := rapideIn(t, dir, nil, "check")
	if r.code != 2 {
		t.Fatalf("exit code %d, want 2:\n%s", r.code, r.stdout)
	}
	golden(t, "broken-capability", r)
}

func TestProveCatchesTautologicalExpectation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, ".rapide", "rapide.yaml"), `version: 0
steps:
  - given: a value {string}
    params: [v]
    do:
      - set: { val: "{{ v }}" }
  - then: anything passes
    do:
      - expect.value:
          value: "{{ val }}"
          matches: "{{ any() }}"
`)
	mustWrite(t, filepath.Join(dir, ".rapide", "features", "taut.feature"), `Feature: Tautology
  Scenario: Always green
    Given a value "hello"
    Then anything passes
`)
	r := rapideIn(t, dir, nil, "prove", "--no-faults")
	if r.code != 1 {
		t.Fatalf("exit code %d, want 1:\n%s", r.code, r.stdout)
	}
	if !strings.Contains(r.stdout, "ESCAPED") {
		t.Fatalf("expected ESCAPED in prove output:\n%s", r.stdout)
	}
}

func TestNonHTTPCapabilityOnlySuite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	script := filepath.Join(dir, ".rapide", "cap.sh")
	mustWrite(t, script, `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"manifest"'*)
      printf '{"jsonrpc":"2.0","id":1,"result":{"protocol_version":1,"name":"calc","lifecycle":"oneshot","actions":[{"name":"calc.double","params":{"n":{"type":"int","required":true}},"returns":"{ result: int }"}]}}\n'
      ;;
    *'"method":"invoke"'*)
      n=$(printf '%s' "$line" | sed -n 's/.*"n":\([0-9]*\).*/\1/p')
      doubled=$((n * 2))
      printf '{"jsonrpc":"2.0","id":1,"result":{"observation":{"result":%d},"evidence":{"input":%d,"output":%d}}}\n' "$doubled" "$n" "$doubled"
      ;;
    *'"method":"shutdown"'*)
      printf '{"jsonrpc":"2.0","id":2,"result":{}}\n'
      exit 0
      ;;
  esac
done
`)
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, ".rapide", "rapide.yaml"), `version: 0
capabilities:
  calc:
    command: [".rapide/cap.sh"]
steps:
  - when: I double {int}
    params: [n]
    do:
      - calc.double:
          n: "{{ n }}"
  - then: the result is {int}
    params: [want]
    do:
      - expect.last:
          matches: { result: "{{ want }}" }
`)
	mustWrite(t, filepath.Join(dir, ".rapide", "features", "calc.feature"), `Feature: Pure non-HTTP capability
  Scenario: Doubles a number without any SUT or HTTP
    When I double 21
    Then the result is 42
`)
	r := rapideIn(t, dir, nil, "run")
	if r.code != 0 {
		t.Fatalf("exit code %d, want 0:\n%s", r.code, r.stdout)
	}
	if strings.Contains(r.stdout, "sut ") {
		t.Errorf("non-SUT run should not print sut lines:\n%s", r.stdout)
	}
}

func TestCapabilityForbiddenVerdictRejected(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	script := filepath.Join(dir, ".rapide", "badcap.sh")
	mustWrite(t, script, `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"manifest"'*)
      printf '{"jsonrpc":"2.0","id":1,"result":{"protocol_version":1,"name":"bad","lifecycle":"oneshot","actions":[{"name":"bad.judge","params":{}}]}}\n'
      ;;
    *'"method":"invoke"'*)
      printf '{"jsonrpc":"2.0","id":1,"result":{"passed":true,"observation":{"x":1}}}\n'
      ;;
    *'"method":"shutdown"'*)
      printf '{"jsonrpc":"2.0","id":2,"result":{}}\n'
      exit 0
      ;;
  esac
done
`)
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, ".rapide", "rapide.yaml"), `version: 0
capabilities:
  bad:
    command: [".rapide/badcap.sh"]
steps:
  - then: bad capability tries to return a verdict
    do:
      - bad.judge:
          expect: { x: 1 }
`)
	mustWrite(t, filepath.Join(dir, ".rapide", "features", "bad.feature"), `Feature: Hard line
  Scenario: Reject verdict key
    Then bad capability tries to return a verdict
`)
	r := rapideIn(t, dir, nil, "run")
	if r.code != 1 {
		t.Fatalf("exit code %d, want 1:\n%s", r.code, r.stdout)
	}
	if !strings.Contains(r.stdout, `forbidden key "passed"`) {
		t.Fatalf("expected forbidden key error:\n%s", r.stdout)
	}
}

func TestSchemaAndActionsIntrospection(t *testing.T) {
	t.Parallel()
	r := rapide(t, nil, "schema", "--json")
	if r.code != 0 {
		t.Fatalf("schema --json exit %d: %s", r.code, r.stderr)
	}
	var schema map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &schema); err != nil {
		t.Fatalf("invalid schema JSON: %v", err)
	}
	if schema["capability_protocol_version"] != float64(1) {
		t.Errorf("unexpected protocol version: %v", schema["capability_protocol_version"])
	}

	ar := rapide(t, nil, "actions", "--json")
	if ar.code != 0 {
		t.Fatalf("actions --json exit %d: %s", ar.code, ar.stderr)
	}
	if !strings.Contains(ar.stdout, `"receipt.inspect"`) || !strings.Contains(ar.stdout, `"proxy.calls"`) {
		t.Errorf("actions --json should list capability and core actions:\n%s", ar.stdout)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
