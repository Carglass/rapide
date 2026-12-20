// Package e2e runs the rapide binary against fakesut, the service in
// ../fakesut, with and without bug switches, and compares the terminal output
// with golden files. Run `go test ./e2e -update` to rewrite them after an
// intended change, and review the diff.
package e2e

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Carglass/rapide/internal/report"
)

var update = flag.Bool("update", false, "rewrite the golden files")

var (
	rapideBin string
	repoRoot  string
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
	defer os.RemoveAll(dir)
	rapideBin = filepath.Join(dir, "rapide")
	build := exec.Command("go", "build", "-o", rapideBin, "./cmd/rapide")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		return 0, fmt.Errorf("building rapide: %v\n%s", err, out)
	}
	// Warm the build cache, so that every `go run .` of fakesut starts fast.
	warm := exec.Command("go", "build", "-o", filepath.Join(dir, "fakesut"), ".")
	warm.Dir = filepath.Join(root, "fakesut")
	if out, err := warm.CombinedOutput(); err != nil {
		return 0, fmt.Errorf("building fakesut: %v\n%s", err, out)
	}
	return m.Run(), nil
}

type result struct {
	code   int
	stdout string
	outDir string
}

// rapide runs the binary in the fakesut folder with a fixed seed.
func rapide(t *testing.T, env []string, cmd string, args ...string) result {
	t.Helper()
	outDir := t.TempDir()
	full := append([]string{cmd, "--seed", "1"}, args...)
	if cmd == "run" {
		full = append([]string{cmd, "--seed", "1", "--out", outDir}, args...)
	}
	c := exec.Command(rapideBin, full...)
	c.Dir = filepath.Join(repoRoot, "fakesut")
	c.Env = append(os.Environ(), env...)
	out, err := c.Output()
	code := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatalf("running rapide: %v", err)
	}
	return result{code: code, stdout: string(out), outDir: outDir}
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
	if rep.Status != report.Passed || rep.Summary.Passed != 9 || rep.Summary.Failed != 0 {
		t.Errorf("report: status %s, summary %+v", rep.Status, rep.Summary)
	}
	var suites struct {
		Tests    int `xml:"tests,attr"`
		Failures int `xml:"failures,attr"`
	}
	data, err := os.ReadFile(filepath.Join(r.outDir, "latest", "junit.xml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := xml.Unmarshal(data, &suites); err != nil || suites.Tests != 9 || suites.Failures != 0 {
		t.Errorf("junit.xml: %+v %v", suites, err)
	}
}

// Each bug switch must fail exactly the scenarios that observe the bug, with
// the explanation recorded in the golden file.
func TestBugsAreCaught(t *testing.T) {
	cases := []struct {
		bug    string
		failed []string // scenario names
		path   string   // path of the first mismatch of the first failure
	}{
		{"wrong-status", []string{
			"Matchers check the shape of a response",
			"A new order is pending with its total",
			"A cancelled order cannot be cancelled again",
			"Orders are listed per customer",
		}, "$.status"},
		{"wrong-total", []string{"Matchers check the shape of a response", "A new order is pending with its total"}, "$.body.total"},
		{"never-confirm", []string{"An order is confirmed shortly after it is placed"}, "$.body.status"},
		{"cancel-twice", []string{"A cancelled order cannot be cancelled again"}, "$.status"},
		{"skip-auth", []string{"Orders need a signed-in customer"}, "$.status"},
	}
	for _, c := range cases {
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

func TestCheckResolvesEveryStep(t *testing.T) {
	t.Parallel()
	r := rapide(t, nil, "check")
	if r.code != 0 || !strings.HasPrefix(r.stdout, "OK  9 scenarios") {
		t.Fatalf("exit code %d:\n%s", r.code, r.stdout)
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
