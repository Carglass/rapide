// Package runner runs a suite: it loads the system description, discovers
// capability manifests, validates everything up front, starts managed
// participants and recording proxies, runs scenarios with vacuity enforcement,
// and writes evidence and provenance.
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
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	tagexpressions "github.com/cucumber/tag-expressions/go/v11"

	"github.com/Carglass/rapide/internal/actions"
	"github.com/Carglass/rapide/internal/capability"
	"github.com/Carglass/rapide/internal/config"
	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/feature"
	"github.com/Carglass/rapide/internal/match"
	"github.com/Carglass/rapide/internal/proxy"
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
	ConfigPath  string   // empty: look for .rapide/rapide.yaml from the current directory up
	Paths       []string // feature files or folders, optionally file:line; empty: the features folder
	Tags        string   // a Cucumber tag expression
	OutDir      string   // empty: the out folder next to rapide.yaml
	Seed        int64    // 0: pick one
	Check       bool     // load and resolve steps without running anything
	Version     string
	Stdout      io.Writer
	FaultEnv    map[string]string // optional env overrides injected by rapide prove
	OnAssertion func(CapturedAssertion)
}

// CapturedAssertion records one expectation evaluated during a passing run.
type CapturedAssertion struct {
	ScenarioName        string
	ScenarioURI         string
	ScenarioLine        int
	StepText            string
	StepLine            int
	Action              string
	ActionSource        string
	Expected            any
	Actual              any
	SelfReferential     bool
	LeafCandidates      func(rawLeaf any) []any
	Sanitize            func([]match.Mismatch, any) []match.Mismatch
	Reeval              func(mutated any) (any, error)
	CheckValueTautology func() (reason string, unproven bool)
}

// planned is a scenario with each step resolved to its definition.
type planned struct {
	sc      *feature.Scenario
	matches []*steps.Match
}

// Run runs a suite and returns the process exit code.
func Run(ctx context.Context, o Options) int {
	code, _ := runWithReport(ctx, o)
	return code
}

func runWithReport(ctx context.Context, o Options) (int, *report.Report) {
	cwd, _ := os.Getwd()
	out := &report.Printer{W: o.Stdout, Cwd: cwd, ProjectRoot: cwd}
	rep := &report.Report{Version: o.Version, StartedAt: time.Now(), Scenarios: []*report.Scenario{}}

	cfgPath := o.ConfigPath
	if cfgPath == "" {
		found, err := config.Find(cwd)
		if err != nil {
			fmt.Fprintf(o.Stdout, "CONFIG ERROR\n  %v\n", err)
			return ExitConfig, rep
		}
		cfgPath = found
	}
	cfgAbs, _ := filepath.Abs(cfgPath)
	rep.Config = cfgAbs

	cfg, err := config.Load(cfgPath)
	if cfg == nil {
		return configError(out, rep, err, ""), rep
	}
	out.ProjectRoot = cfg.ProjectRoot
	for _, p := range cfg.Participants {
		if p.Role == "sut" {
			out.HasSUT = true
			break
		}
	}

	engine, engErr := expr.New()
	if engErr != nil {
		return configError(out, rep, engErr, ""), rep
	}

	var problems config.Errors
	collect := func(err error) {
		if errs, ok := errors.AsType[config.Errors](err); ok {
			problems = append(problems, errs...)
		} else if err != nil {
			problems = append(problems, &config.Error{Source: cfg.Rel(cfg.Path), Msg: err.Error()})
		}
	}
	collect(err)

	reg := actions.NewRegistry()
	proxies := map[string]*proxy.Instance{}
	proxyNames := make([]string, 0, len(cfg.Proxies))
	for _, p := range cfg.Proxies {
		proxyNames = append(proxyNames, p.Name)
	}
	proxy.RegisterAction(reg, proxies, proxyNames...)

	// Load project capability manifests before validating steps so rapide check
	// validates every project capability invocation up front.
	previewBase, varErr := PreviewBaseScope(cfg, engine)
	collect(varErr)
	caps, capErrs := capability.Load(ctx, cfg, reg, engine, previewBase)
	if ctx.Err() != nil {
		return ExitInterrupted, rep
	}
	problems = append(problems, capErrs...)

	stepReg, stepErr := steps.New(cfg)
	collect(stepErr)
	problems = append(problems, reg.Validate(cfg)...)
	if len(problems) > 0 {
		problems.Sort()
		return configError(out, rep, problems, ""), rep
	}

	scenarios, err := selectScenarios(o, cfg)
	if err != nil {
		return configError(out, rep, err, ""), rep
	}
	if len(scenarios) == 0 {
		// Only a bare check may pass: a filter that selects nothing is a mistake,
		// and a run without scenarios would be a silent green.
		if o.Check && len(o.Paths) == 0 && o.Tags == "" {
			fmt.Fprintf(o.Stdout, "OK  config is valid, no scenarios yet (`rapide run` needs at least one)\n")
			return ExitPassed, rep
		}
		return configError(out, rep, errors.New("no scenarios to run: check the paths and --tags"), ""), rep
	}

	plan, unresolved := resolve(stepReg, scenarios)
	if len(unresolved) > 0 {
		e := &report.RunError{
			Kind: "undefined", Problems: unresolved,
			Message: fmt.Sprintf("%d step%s without a single definition", len(unresolved), plural(len(unresolved))),
		}
		out.RunError(e, "")
		return ExitConfig, rep
	}
	if o.Check {
		n := 0
		for _, p := range plan {
			n += len(p.matches)
		}
		fmt.Fprintf(o.Stdout, "OK  %d scenario%s, %d step%s, every step defined\n", len(plan), plural(len(plan)), n, plural(n))
		return ExitPassed, rep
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
		return configError(out, rep, err, ""), rep
	}
	prepareOutBase(outBase, rep.RunID)
	rep.Provenance = computeProvenance(cfg, scenarios, caps)

	r := &run{
		cfg:         cfg,
		rep:         rep,
		runDir:      runDir,
		out:         out,
		engine:      engine,
		reg:         reg,
		caps:        caps,
		proxies:     proxies,
		faultEnv:    o.FaultEnv,
		onAssertion: o.OnAssertion,
		covSeen:     map[string]bool{},
		gapSeen:     map[string]bool{},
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
	return code, rep
}

// selectScenarios loads the scenarios named by the paths and tags of o, or every
// scenario in the features folder.
func selectScenarios(o Options, cfg *config.Config) ([]*feature.Scenario, error) {
	selectors := make([]feature.Selector, 0, len(o.Paths))
	for _, p := range o.Paths {
		selectors = append(selectors, feature.ParseSelector(p))
	}
	if len(selectors) == 0 {
		// A project being set up may have no features folder yet.
		dir := filepath.Join(cfg.Dir, "features")
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		selectors = []feature.Selector{{Path: dir}}
	}
	scenarios, err := feature.Load(selectors, cfg.ProjectRoot)
	if err != nil || o.Tags == "" {
		return scenarios, err
	}
	tags, err := tagexpressions.Parse(o.Tags)
	if err != nil {
		return nil, fmt.Errorf("--tags %q: %w", o.Tags, err)
	}
	var kept []*feature.Scenario
	for _, s := range scenarios {
		if tags.Evaluate(s.Tags) {
			kept = append(kept, s)
		}
	}
	return kept, nil
}

// PreviewBaseScope constructs the base CEL scope available before runtime
// participants start (used by rapide check, rapide actions, and manifest loading).
func PreviewBaseScope(cfg *config.Config, engine *expr.Engine) (expr.Scope, error) {
	env := currentEnvMap(nil)
	parts := map[string]any{}
	for _, p := range cfg.Participants {
		parts[p.Name] = map[string]any{"url": "", "port": int64(0), "host": "127.0.0.1", "dir": cfg.ProjectRoot}
	}
	prx := map[string]any{}
	for _, p := range cfg.Proxies {
		prx[p.Name] = map[string]any{"url": "", "port": int64(0), "host": "127.0.0.1"}
	}
	sutMap := map[string]any{"url": "", "port": int64(0), "host": "127.0.0.1", "dir": cfg.ProjectRoot}
	for _, p := range cfg.Participants {
		if p.Role == "sut" {
			if sm, ok := parts[p.Name].(map[string]any); ok {
				sutMap = sm
				break
			}
		}
	}
	base := expr.Scope{
		"env":          env,
		"project":      map[string]any{"root": cfg.ProjectRoot},
		"run":          map[string]any{"id": "", "dir": ""},
		"sut":          sutMap,
		"participants": parts,
		"proxies":      prx,
	}
	vars, err := evalVars(engine, cfg.Vars, base)
	base["vars"] = vars
	return base, err
}

// evalVars resolves {{ }} templates inside vars: against project/env/run scope.
func evalVars(engine *expr.Engine, raw map[string]any, scope expr.Scope) (map[string]any, error) {
	if engine == nil || len(raw) == 0 {
		return raw, nil
	}
	v, err := engine.Eval(raw, scope)
	if err != nil {
		return raw, fmt.Errorf("vars: %w", err)
	}
	if m, ok := v.(map[string]any); ok {
		return m, nil
	}
	return raw, nil
}

func currentEnvMap(overrides map[string]string) map[string]any {
	env := map[string]any{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	for k, v := range overrides {
		env[k] = v
	}
	return env
}

// resolve finds the definition of every step, and reports every step that has
// none or several.
func resolve(reg *steps.Registry, scenarios []*feature.Scenario) ([]*planned, []*report.Problem) {
	plan := make([]*planned, 0, len(scenarios))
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
			var u *steps.UndefinedError
			var a *steps.AmbiguousError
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
	if errs, ok := errors.AsType[config.Errors](err); ok {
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

// traceIDs generates deterministic W3C traceparent metadata from the scenario seed.
func traceIDs(seed int64, uri string, line int) (traceID, traceparent string) {
	h1 := fnv.New64a()
	fmt.Fprintf(h1, "trace1/%d/%s:%d", seed, uri, line)
	h2 := fnv.New64a()
	fmt.Fprintf(h2, "trace2/%d/%s:%d", seed, uri, line)
	h3 := fnv.New64a()
	fmt.Fprintf(h3, "span/%d/%s:%d", seed, uri, line)
	tid := fmt.Sprintf("%016x%016x", h1.Sum64(), h2.Sum64())
	sid := fmt.Sprintf("%016x", h3.Sum64())
	return tid, fmt.Sprintf("00-%s-%s-01", tid, sid)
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

type runningParticipant struct {
	spec     *config.Participant
	rep      *report.Participant
	proc     *sut.Process
	freshDir string
}

// startParticipant launches one managed participant and waits for its readiness probe.
func (r *run) startParticipant(ctx context.Context, spec *config.Participant) (*runningParticipant, error) {
	port := spec.Port
	if spec.NeedPort && port == 0 {
		p, err := sut.FreePort(ctx)
		if err != nil {
			return nil, err
		}
		port = p
	}
	urlStr := ""
	if port > 0 {
		urlStr = fmt.Sprintf("http://127.0.0.1:%d", port)
	}

	dir := r.cfg.ProjectRoot
	var freshDir string
	switch spec.Workdir {
	case "":
	case "fresh":
		tmp, err := os.MkdirTemp("", "rapide-"+spec.Name+"-")
		if err != nil {
			return nil, err
		}
		freshDir = tmp
		dir = tmp
	default:
		dir = spec.Workdir
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(r.cfg.ProjectRoot, dir)
		}
	}

	info := map[string]any{"url": urlStr, "port": int64(port), "host": "127.0.0.1", "dir": dir}
	r.participantsScope[spec.Name] = info
	if r.isPrimarySUT(spec) {
		r.base["sut"] = info
	}

	command := make([]string, len(spec.Command))
	for i, c := range spec.Command {
		v, err := r.engine.EvalString(c, r.base)
		if err != nil {
			cleanupDir(freshDir)
			return nil, fmt.Errorf("%s.command: %w", spec.Name, err)
		}
		text, err := expr.Text(v)
		if err != nil {
			cleanupDir(freshDir)
			return nil, fmt.Errorf("%s.command: %w", spec.Name, err)
		}
		command[i] = text
	}
	if strings.Contains(command[0], "/") && !filepath.IsAbs(command[0]) {
		command[0] = filepath.Join(r.cfg.ProjectRoot, command[0])
	}

	var env []string
	names := make([]string, 0, len(spec.Env))
	for k := range spec.Env {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		v, err := r.engine.EvalString(spec.Env[k], r.base)
		if err != nil {
			cleanupDir(freshDir)
			return nil, fmt.Errorf("%s.env.%s: %w", spec.Name, k, err)
		}
		text, err := expr.Text(v)
		if err != nil {
			cleanupDir(freshDir)
			return nil, fmt.Errorf("%s.env.%s: %w", spec.Name, k, err)
		}
		env = append(env, k+"="+text)
	}
	// Inject fault overrides (from rapide prove) directly into participant env.
	if len(r.faultEnv) > 0 {
		fks := make([]string, 0, len(r.faultEnv))
		for k := range r.faultEnv {
			fks = append(fks, k)
		}
		sort.Strings(fks)
		for _, k := range fks {
			env = append(env, k+"="+r.faultEnv[k])
		}
	}

	logName := spec.Name + ".log"
	fullEnv := sut.Environ(os.Environ(), spec.InheritEnv, env)
	repPart := &report.Participant{
		Name:    spec.Name,
		Role:    spec.Role,
		Command: command,
		Dir:     dir,
		URL:     urlStr,
		Port:    port,
		Log:     logName,
	}
	proc, err := sut.Start(sut.Spec{
		Name:    spec.Name,
		Command: command,
		Dir:     dir,
		Env:     fullEnv,
		LogPath: filepath.Join(r.runDir, logName),
	})
	if err != nil {
		cleanupDir(freshDir)
		return nil, fmt.Errorf("could not start %s: %w", strings.Join(command, " "), err)
	}
	rp := &runningParticipant{spec: spec, rep: repPart, proc: proc, freshDir: freshDir}

	start := time.Now()
	switch spec.Ready.Kind {
	case "http":
		err = proc.WaitReady(ctx, urlStr+spec.Ready.Path, spec.Ready.Status, spec.Ready.Timeout)
	case "tcp":
		addr := spec.Ready.TCP
		if addr == "" {
			addr = fmt.Sprintf("127.0.0.1:%d", port)
		} else {
			v, evalErr := r.engine.EvalString(addr, r.base)
			if evalErr != nil {
				err = evalErr
			} else {
				addr, err = expr.Text(v)
			}
		}
		if err == nil {
			err = proc.WaitReadyTCP(ctx, addr, spec.Ready.Timeout)
		}
	case "command":
		probeCmd := make([]string, len(spec.Ready.Command))
		for i, c := range spec.Ready.Command {
			v, evalErr := r.engine.EvalString(c, r.base)
			if evalErr != nil {
				err = evalErr
				break
			}
			probeCmd[i], err = expr.Text(v)
			if err != nil {
				break
			}
		}
		if err == nil {
			if len(probeCmd) > 0 && strings.Contains(probeCmd[0], "/") && !filepath.IsAbs(probeCmd[0]) {
				probeCmd[0] = filepath.Join(r.cfg.ProjectRoot, probeCmd[0])
			}
			err = proc.WaitReadyCommand(ctx, probeCmd, dir, fullEnv, spec.Ready.Timeout)
		}
	case "none", "":
		// Ready immediately.
	}
	if err != nil {
		return rp, err
	}
	repPart.ReadyMS = time.Since(start).Milliseconds()
	return rp, nil
}

func cleanupDir(dir string) {
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func (r *run) startProxies(ctx context.Context) error {
	for _, p := range r.cfg.Proxies {
		v, err := r.engine.EvalString(p.Target, r.base)
		if err != nil {
			return fmt.Errorf("proxies.%s.target: %w", p.Name, err)
		}
		target, err := expr.Text(v)
		if err != nil {
			return fmt.Errorf("proxies.%s.target: %w", p.Name, err)
		}
		inst, err := proxy.Start(ctx, p.Name, target, p.Port)
		if err != nil {
			return err
		}
		r.proxies[p.Name] = inst
		r.proxyOrder = append(r.proxyOrder, inst)
		r.proxiesScope[p.Name] = map[string]any{
			"url":  inst.URL,
			"port": int64(inst.Port),
			"host": "127.0.0.1",
		}
	}
	return nil
}

func (r *run) stopAll() {
	r.caps.Close()
	var wg sync.WaitGroup
	for _, rp := range r.participants {
		if rp.proc != nil {
			wg.Go(func() { rp.proc.Stop(5 * time.Second) })
		}
	}
	wg.Wait()
	for _, rp := range slices.Backward(r.participants) {
		cleanupDir(rp.freshDir)
	}
	for _, v := range slices.Backward(r.proxyOrder) {
		v.Close()
	}
}

// recordCoverage deduplicates observed surface points onto the report.
func (r *run) recordCoverage(surface, id string) {
	key := surface + "\x00" + id
	r.metaMu.Lock()
	defer r.metaMu.Unlock()
	if !r.covSeen[key] {
		r.covSeen[key] = true
		r.rep.Coverage = append(r.rep.Coverage, report.CoveragePoint{Surface: surface, ID: id})
	}
}

// recordGap deduplicates run-level evidence gaps onto the report.
func (r *run) recordGap(msg string) {
	r.metaMu.Lock()
	defer r.metaMu.Unlock()
	if !r.gapSeen[msg] {
		r.gapSeen[msg] = true
		r.rep.EvidenceGaps = append(r.rep.EvidenceGaps, msg)
	}
}
