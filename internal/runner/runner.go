// Package runner runs a suite: it loads the system description and the
// features, starts the system under test, runs each scenario and writes the
// evidence.
package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	tagexpressions "github.com/cucumber/tag-expressions/go/v11"

	"github.com/Carglass/rapide/internal/actions"
	"github.com/Carglass/rapide/internal/config"
	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/feature"
	"github.com/Carglass/rapide/internal/report"
	"github.com/Carglass/rapide/internal/steps"
	"github.com/Carglass/rapide/internal/sut"
)

// Exit codes.
const (
	ExitPassed      = 0
	ExitFailed      = 1
	ExitConfig      = 2
	ExitSUT         = 3
	ExitInterrupted = 130
)

// keepRuns is how many run folders are kept in the output folder.
const keepRuns = 20

// Options configures a run.
type Options struct {
	ConfigPath string   // empty: look for .rapide/rapide.yaml from the current directory up
	Paths      []string // feature files or folders, optionally file:line; empty: the features folder
	Tags       string   // a Cucumber tag expression
	OutDir     string   // empty: the out folder next to rapide.yaml
	Seed       int64    // 0: pick one
	Check      bool     // load and resolve steps without running anything
	Version    string
	Stdout     io.Writer
}

// planned is a scenario with each step resolved to its definition.
type planned struct {
	sc      *feature.Scenario
	matches []*steps.Match
}

// Run runs a suite and returns the process exit code.
func Run(ctx context.Context, o Options) int {
	cwd, _ := os.Getwd()
	out := &report.Printer{W: o.Stdout, Cwd: cwd, ProjectRoot: cwd}
	rep := &report.Report{Version: o.Version, StartedAt: time.Now(), Scenarios: []*report.Scenario{}}

	cfgPath := o.ConfigPath
	if cfgPath == "" {
		found, err := config.Find(cwd)
		if err != nil {
			fmt.Fprintf(o.Stdout, "CONFIG ERROR\n  %v\n", err)
			return ExitConfig
		}
		cfgPath = found
	}
	cfgAbs, _ := filepath.Abs(cfgPath)
	rep.Config = cfgAbs

	cfg, err := config.Load(cfgPath)
	if cfg == nil {
		return configError(out, rep, err, "")
	}
	out.ProjectRoot = cfg.ProjectRoot
	var problems config.Errors
	collect := func(err error) {
		var errs config.Errors
		if errors.As(err, &errs) {
			problems = append(problems, errs...)
		} else if err != nil {
			problems = append(problems, &config.Error{Source: cfg.Rel(cfg.Path), Msg: err.Error()})
		}
	}
	collect(err)
	reg, err := steps.New(cfg)
	collect(err)
	problems = append(problems, actions.Validate(cfg)...)
	if len(problems) > 0 {
		problems.Sort()
		return configError(out, rep, problems, "")
	}

	selectors := make([]feature.Selector, 0, len(o.Paths))
	for _, p := range o.Paths {
		selectors = append(selectors, feature.ParseSelector(p))
	}
	if len(selectors) == 0 {
		selectors = []feature.Selector{{Path: filepath.Join(cfg.Dir, "features")}}
	}
	scenarios, err := feature.Load(selectors, cfg.ProjectRoot)
	if err != nil {
		return configError(out, rep, err, "")
	}
	if o.Tags != "" {
		tags, err := tagexpressions.Parse(o.Tags)
		if err != nil {
			return configError(out, rep, fmt.Errorf("--tags %q: %v", o.Tags, err), "")
		}
		var kept []*feature.Scenario
		for _, s := range scenarios {
			if tags.Evaluate(s.Tags) {
				kept = append(kept, s)
			}
		}
		scenarios = kept
	}
	if len(scenarios) == 0 {
		return configError(out, rep, errors.New("no scenarios to run: check the paths and --tags"), "")
	}

	plan, unresolved := resolve(cfg, reg, scenarios)
	if len(unresolved) > 0 {
		e := &report.RunError{Kind: "undefined", Problems: unresolved,
			Message: fmt.Sprintf("%d step%s without a single definition", len(unresolved), plural(len(unresolved)))}
		out.RunError(e, "")
		return ExitConfig
	}
	if o.Check {
		n := 0
		for _, p := range plan {
			n += len(p.matches)
		}
		fmt.Fprintf(o.Stdout, "OK  %d scenario%s, %d step%s, every step defined\n", len(plan), plural(len(plan)), n, plural(n))
		return ExitPassed
	}

	rep.Seed = o.Seed
	if rep.Seed == 0 {
		n, _ := rand.Int(rand.Reader, big.NewInt(999999))
		rep.Seed = n.Int64() + 1
	}
	outBase := o.OutDir
	if outBase == "" {
		outBase = filepath.Join(cfg.Dir, "out")
	}
	outBase, _ = filepath.Abs(outBase)
	rep.RunID = newRunID()
	runDir := filepath.Join(outBase, rep.RunID)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return configError(out, rep, err, "")
	}
	prepareOutBase(outBase, rep.RunID)

	r := &run{cfg: cfg, rep: rep, runDir: runDir, out: out}
	if r.engine, err = expr.New(); err != nil {
		return configError(out, rep, err, runDir)
	}
	out.Header(rep, len(plan))
	code := r.execute(ctx, plan)
	rep.DurationMS = time.Since(rep.StartedAt).Milliseconds()
	rep.Count()
	if rep.Status == "" {
		rep.Status = report.Passed
		if rep.Summary.Failed > 0 || rep.Summary.Skipped > 0 {
			rep.Status = report.Failed
		}
	}
	if err := rep.WriteJSON(filepath.Join(runDir, "report.json")); err != nil {
		fmt.Fprintf(o.Stdout, "could not write report.json: %v\n", err)
	}
	if rep.Error == nil {
		failureText := func(s *report.Scenario) string { return out.Failure(s, runDir) }
		if err := rep.WriteJUnit(filepath.Join(runDir, "junit.xml"), failureText); err != nil {
			fmt.Fprintf(o.Stdout, "could not write junit.xml: %v\n", err)
		}
		out.Footer(rep, runDir)
	}
	linkLatest(outBase, rep.RunID)
	if code == ExitPassed && rep.Status == report.Failed {
		code = ExitFailed
	}
	return code
}

// resolve finds the definition of every step, and reports every step that has
// none or several.
func resolve(cfg *config.Config, reg *steps.Registry, scenarios []*feature.Scenario) ([]*planned, []*report.Problem) {
	var plan []*planned
	var problems []*report.Problem
	seen := map[string]bool{}
	for _, sc := range scenarios {
		p := &planned{sc: sc}
		for _, st := range sc.Steps {
			m, err := reg.Find(st.Text)
			if err == nil {
				p.matches = append(p.matches, m)
				continue
			}
			if seen[st.Text] {
				continue
			}
			seen[st.Text] = true
			pr := &report.Problem{Source: fmt.Sprintf("%s:%d", sc.URI, st.Line), Text: st.Keyword + st.Text}
			var u *steps.Undefined
			var a *steps.Ambiguous
			switch {
			case errors.As(err, &u):
				pr.Message = "undefined"
				for _, d := range u.Closest {
					pr.Closest = append(pr.Closest, fmt.Sprintf("%s  %s", d.Source, d.Pattern))
				}
				pr.Snippet = u.Snippet
			case errors.As(err, &a):
				pr.Message = "ambiguous"
				for _, d := range a.Defs {
					pr.Closest = append(pr.Closest, fmt.Sprintf("%s  %s", d.Source, d.Pattern))
				}
			default:
				pr.Message = err.Error()
			}
			problems = append(problems, pr)
		}
		plan = append(plan, p)
	}
	return plan, problems
}

func configError(out *report.Printer, rep *report.Report, err error, runDir string) int {
	e := &report.RunError{Kind: "config", Message: err.Error()}
	var errs config.Errors
	if errors.As(err, &errs) {
		for _, ce := range errs {
			e.Problems = append(e.Problems, &report.Problem{Source: ce.Source, Message: ce.Msg})
		}
	}
	rep.Error = e
	rep.Status = report.Errored
	out.RunError(e, runDir)
	return ExitConfig
}

// newRunID names a run folder so that names sort by time.
func newRunID() string {
	b := make([]byte, 2)
	_, _ = rand.Read(b)
	return time.Now().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

// prepareOutBase keeps run folders out of version control and removes old ones.
func prepareOutBase(outBase, current string) {
	ignore := filepath.Join(outBase, ".gitignore")
	if _, err := os.Stat(ignore); errors.Is(err, os.ErrNotExist) {
		_ = os.WriteFile(ignore, []byte("# rapide run output\n*\n"), 0o644)
	}
	entries, err := os.ReadDir(outBase)
	if err != nil {
		return
	}
	var runs []string
	for _, e := range entries {
		if e.IsDir() && len(e.Name()) == len(current) && e.Name() != current {
			runs = append(runs, e.Name())
		}
	}
	sort.Strings(runs)
	for len(runs) >= keepRuns {
		_ = os.RemoveAll(filepath.Join(outBase, runs[0]))
		runs = runs[1:]
	}
}

func linkLatest(outBase, runID string) {
	link := filepath.Join(outBase, "latest")
	_ = os.Remove(link)
	_ = os.Symlink(runID, link)
}

// uid returns a short identifier for a scenario. It depends only on the seed
// and the scenario's place in its file, so a rerun with the same seed reuses it.
func uid(seed int64, uri string, line int) string {
	h := fnv.New64a()
	fmt.Fprintf(h, "%d/%s:%d", seed, uri, line)
	s := strconv.FormatUint(h.Sum64(), 36)
	for len(s) < 8 {
		s = "0" + s
	}
	return s[:8]
}

func slug(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 60 {
			break
		}
	}
	return strings.TrimRight(b.String(), "-")
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// startSUT starts the system under test and waits until it is ready.
func (r *run) startSUT(ctx context.Context) error {
	s := r.cfg.SUT
	port := s.Port
	if port == 0 {
		p, err := sut.FreePort()
		if err != nil {
			return err
		}
		port = p
	}
	r.sutURL = fmt.Sprintf("http://127.0.0.1:%d", port)
	r.base["sut"] = map[string]any{"url": r.sutURL, "port": int64(port), "host": "127.0.0.1"}

	command := make([]string, len(s.Command))
	for i, c := range s.Command {
		v, err := r.engine.EvalString(c, r.base)
		if err != nil {
			return fmt.Errorf("sut.command: %w", err)
		}
		text, err := expr.Text(v)
		if err != nil {
			return fmt.Errorf("sut.command: %w", err)
		}
		command[i] = text
	}
	if strings.Contains(command[0], "/") && !filepath.IsAbs(command[0]) {
		command[0] = filepath.Join(r.cfg.ProjectRoot, command[0])
	}
	var env []string
	names := make([]string, 0, len(s.Env))
	for k := range s.Env {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		v, err := r.engine.EvalString(s.Env[k], r.base)
		if err != nil {
			return fmt.Errorf("sut.env.%s: %w", k, err)
		}
		text, err := expr.Text(v)
		if err != nil {
			return fmt.Errorf("sut.env.%s: %w", k, err)
		}
		env = append(env, k+"="+text)
	}

	dir := r.cfg.ProjectRoot
	switch s.Workdir {
	case "":
	case "fresh":
		tmp, err := os.MkdirTemp("", "rapide-sut-")
		if err != nil {
			return err
		}
		r.freshDir = tmp
		dir = tmp
	default:
		dir = s.Workdir
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(r.cfg.ProjectRoot, dir)
		}
	}

	r.rep.SUT = &report.SUT{Command: command, Dir: dir, URL: r.sutURL, Log: "sut.log"}
	proc, err := sut.Start(sut.Spec{
		Command: command,
		Dir:     dir,
		Env:     sut.Environ(os.Environ(), s.InheritEnv, env),
		LogPath: filepath.Join(r.runDir, "sut.log"),
	})
	if err != nil {
		return fmt.Errorf("could not start %s: %w", strings.Join(command, " "), err)
	}
	r.proc = proc
	start := time.Now()
	if err := proc.WaitReady(ctx, r.sutURL+s.Ready.Path, s.Ready.Status, s.Ready.Timeout); err != nil {
		return err
	}
	r.rep.SUT.ReadyMS = time.Since(start).Milliseconds()
	return nil
}
