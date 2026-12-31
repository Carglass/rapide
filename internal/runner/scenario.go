package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Carglass/rapide/internal/actions"
	"github.com/Carglass/rapide/internal/capability"
	"github.com/Carglass/rapide/internal/config"
	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/feature"
	"github.com/Carglass/rapide/internal/match"
	"github.com/Carglass/rapide/internal/proxy"
	"github.com/Carglass/rapide/internal/report"
)

// run is the state of one run.
type run struct {
	cfg               *config.Config
	rep               *report.Report
	runDir            string
	out               *report.Printer
	engine            *expr.Engine
	reg               *actions.Registry
	caps              *capability.Manager
	proxies           map[string]*proxy.Instance
	proxyOrder        []*proxy.Instance
	faultEnv          map[string]string
	onAssertion       func(CapturedAssertion)
	base              expr.Scope // variables every expression sees
	participantsScope map[string]any
	proxiesScope      map[string]any
	participants      []*runningParticipant
	sutPart           *runningParticipant

	metaMu  sync.Mutex
	covSeen map[string]bool
	gapSeen map[string]bool

	tlMu     sync.Mutex
	activeTL *timeline
}

// isReserved reports whether name cannot be saved to: expressions always define them.
func isReserved(name string) bool {
	switch name {
	case "vars", "sut", "participants", "proxies", "env", "project", "run", "uid", "now", "scenario", "observation", "response", "docstring", "table":
		return true
	default:
		return false
	}
}

func (r *run) execute(ctx context.Context, plan []*planned) int {
	r.participantsScope = map[string]any{}
	r.proxiesScope = map[string]any{}
	r.base = expr.Scope{
		"env":          currentEnvMap(r.faultEnv),
		"project":      map[string]any{"root": r.cfg.ProjectRoot},
		"run":          map[string]any{"id": r.rep.RunID, "dir": r.runDir},
		"sut":          map[string]any{},
		"participants": r.participantsScope,
		"proxies":      r.proxiesScope,
	}
	vars, err := evalVars(r.engine, r.cfg.Vars, r.base)
	if err != nil {
		return configError(r.out, r.rep, err, r.runDir)
	}
	r.base["vars"] = vars

	defer r.stopAll() //nolint:contextcheck // Teardown must run to the end even when the run's context is cancelled.

	// Startup order:
	// 1. Non-SUT participants (e.g. stateful mocks, databases, actors)
	// 2. Recording proxies (can target non-SUT participants)
	// 3. SUT participants (can reference both services and proxies in env)
	var serviceSpecs, sutSpecs []*config.Participant
	for _, p := range r.cfg.Participants {
		if p.Role == "sut" {
			sutSpecs = append(sutSpecs, p)
		} else {
			serviceSpecs = append(serviceSpecs, p)
		}
	}

	for _, sp := range serviceSpecs {
		if code, ok := r.launchAndRecordParticipant(ctx, sp); !ok {
			return code
		}
	}
	if err := r.startProxies(ctx); err != nil {
		e := &report.RunError{Kind: "participant", Message: err.Error()}
		r.rep.Error = e
		r.rep.Status = report.Errored
		r.out.RunError(e, r.runDir)
		return ExitSUT
	}
	for _, sp := range sutSpecs {
		if code, ok := r.launchAndRecordParticipant(ctx, sp); !ok {
			return code
		}
	}
	if len(r.participants) > 0 {
		r.out.Blank()
	}

	// Prepare capabilities (bind runtime scope, log hooks, start lifecycle:"run" caps).
	capLog := func(name, line string) {
		r.tlMu.Lock()
		tl := r.activeTL
		r.tlMu.Unlock()
		if tl != nil {
			tl.add("capability_log", map[string]any{"capability": name, "line": line})
		}
	}
	if err := r.caps.PrepareRun(r.runDir, r.base, r.faultEnv, capLog); err != nil {
		e := &report.RunError{Kind: "capability", Message: err.Error()}
		r.rep.Error = e
		r.rep.Status = report.Errored
		r.out.RunError(e, r.runDir)
		return ExitSUT
	}

	code := ExitPassed
	var stopReason string
	for i, p := range plan {
		res := &report.Scenario{
			Index: i + 1, Feature: p.sc.Feature, Name: p.sc.Name, URI: p.sc.URI, Line: p.sc.Line, Example: p.sc.Example, Tags: p.sc.Tags,
		}
		r.rep.Scenarios = append(r.rep.Scenarios, res)
		if stopReason != "" {
			skipAll(res, p.sc)
			r.out.ScenarioDone(res)
			continue
		}
		r.runScenario(ctx, i, p, res)
		r.out.ScenarioDone(res)
		if ctx.Err() != nil {
			stopReason = "interrupted"
			code = ExitInterrupted
			continue
		}
		for _, rp := range r.participants {
			if exited, exitCode := rp.proc.Exited(); exited {
				c := exitCode
				rp.rep.ExitCode = &c
				if rp == r.sutPart && r.rep.SUT != nil {
					r.rep.SUT.ExitCode = &c
				}
				if rp.spec.Role == "sut" && stopReason == "" {
					stopReason = fmt.Sprintf("the SUT exited with code %d", exitCode)
					r.rep.Status = report.Failed
					if code == ExitPassed {
						code = ExitFailed
					}
					fmt.Fprintf(r.out.W, "\nSUT EXITED  with code %d during %q: the remaining scenarios are skipped\n", exitCode, p.sc.Name)
				}
			}
		}
	}
	return code
}

func (r *run) launchAndRecordParticipant(ctx context.Context, sp *config.Participant) (int, bool) {
	rp, err := r.startParticipant(ctx, sp)
	if rp != nil {
		r.participants = append(r.participants, rp)
	}
	if err != nil {
		kind := "participant"
		if sp.Role == "sut" {
			kind = "sut"
		}
		e := &report.RunError{Kind: kind, Participant: sp.Name, Message: err.Error()}
		if rp != nil && rp.rep != nil {
			e.Command = r.out.Command(rp.rep.Command) + "  (in " + r.out.Abs(rp.rep.Dir) + ")"
		}
		if rp != nil && rp.proc != nil {
			e.SUTLog = rp.proc.Tail(30)
		}
		r.rep.Error = e
		r.rep.Status = report.Errored
		r.out.RunError(e, r.runDir)
		if ctx.Err() != nil {
			return ExitInterrupted, false
		}
		return ExitSUT, false
	}
	r.rep.Participants = append(r.rep.Participants, rp.rep)
	if sp.Role == "sut" && r.sutPart == nil {
		r.sutPart = rp
		r.rep.SUT = &report.SUT{
			Command: rp.rep.Command,
			Dir:     rp.rep.Dir,
			URL:     rp.rep.URL,
			ReadyMS: rp.rep.ReadyMS,
			Log:     rp.rep.Log,
		}
	}
	r.out.ParticipantReady(rp.rep)
	return 0, true
}

func skipAll(res *report.Scenario, sc *feature.Scenario) {
	res.Status = report.Skipped
	for _, st := range sc.Steps {
		res.Steps = append(res.Steps, &report.Step{Keyword: st.Keyword, Text: st.Text, Line: st.Line, Status: report.Skipped})
	}
}

// scenario is the state of one running scenario; it implements actions.Scenario.
type scenario struct {
	r             *run
	sc            *feature.Scenario
	uid           string
	traceID       string
	traceparent   string
	scenarioDir   string
	info          map[string]any
	vars          map[string]any // values saved by steps
	lastObs       any
	lastEv        []actions.EvidenceItem
	sanitizers    []func([]match.Mismatch, any) []match.Mismatch
	obsSeq        uint64
	lastObsID     uint64
	aliases       map[string]any // protocol-agnostic scope aliases (e.g. "response")
	aliasEv       map[string][]actions.EvidenceItem
	aliasObsID    map[string]uint64
	step          expr.Scope // current step's parameters, docstring and table
	stepDocRaw    any        // un-evaluated doc string template for the current step
	stepDocObsSeq uint64     // s.obsSeq when stepDocRaw was evaluated at step start
	timeline      *timeline
	res           *report.Scenario

	// Per-step assertion tracking for vacuity enforcement and rapide prove.
	currentStep    *feature.Step
	currentAction  *config.Action
	stepAssertions int
	artifactSeq    int
}

func (r *run) runScenario(ctx context.Context, index int, p *planned, res *report.Scenario) {
	start := time.Now()
	relDir := filepath.Join("scenarios", fmt.Sprintf("%02d-%s", index+1, slug(p.sc.Feature+" "+p.sc.Name)))
	absDir := filepath.Join(r.runDir, relDir)
	res.Timeline = filepath.Join(relDir, "timeline.jsonl")
	tl := newTimeline(filepath.Join(r.runDir, res.Timeline), start)
	defer tl.close()

	r.tlMu.Lock()
	r.activeTL = tl
	r.tlMu.Unlock()
	defer func() {
		r.tlMu.Lock()
		r.activeTL = nil
		r.tlMu.Unlock()
	}()

	// Reset recording proxies and attach timeline hooks.
	for _, prx := range r.proxyOrder {
		prx.Reset()
		prx.OnCall(func(c proxy.Call) {
			tl.add("proxy_http", c)
		})
	}
	defer func() {
		for _, prx := range r.proxyOrder {
			prx.OnCall(nil)
		}
	}()

	// Collect participant output onto timeline; keep SUT output separately for failure blocks.
	var logMu sync.Mutex
	var sutLog []string
	for _, rp := range r.participants {
		part := rp
		part.proc.OnLine(func(line string) {
			if part == r.sutPart {
				logMu.Lock()
				sutLog = append(sutLog, line)
				logMu.Unlock()
				tl.add("sut_log", map[string]any{"line": line})
			} else {
				tl.add("participant_log", map[string]any{"participant": part.spec.Name, "line": line})
			}
		})
	}
	defer func() {
		for _, rp := range r.participants {
			rp.proc.OnLine(nil)
		}
	}()

	tags := make([]any, len(p.sc.Tags))
	for i, t := range p.sc.Tags {
		tags[i] = t
	}
	tid, tp := traceIDs(r.rep.Seed, p.sc.URI, p.sc.Line)
	s := &scenario{
		r:           r,
		sc:          p.sc,
		uid:         uid(r.rep.Seed, p.sc.URI, p.sc.Line),
		traceID:     tid,
		traceparent: tp,
		scenarioDir: absDir,
		info:        map[string]any{"name": p.sc.Name, "feature": p.sc.Feature, "uri": p.sc.URI, "line": int64(p.sc.Line), "tags": tags},
		vars:        map[string]any{"request_headers": map[string]any{}},
		aliases:     map[string]any{},
		aliasEv:     map[string][]actions.EvidenceItem{},
		aliasObsID:  map[string]uint64{},
		timeline:    tl,
		res:         res,
	}
	tl.add("scenario", map[string]any{"name": p.sc.Name, "uri": p.sc.URI, "line": p.sc.Line, "uid": s.uid, "trace_id": tid})

	defer r.caps.AfterScenario()
	if err := r.caps.BeforeScenario(ctx, s.info); err != nil {
		res.Status = report.Failed
		res.Steps = append(res.Steps, &report.Step{
			Keyword: "Before ",
			Text:    "scenario capability setup",
			Line:    p.sc.Line,
			Status:  report.Failed,
			Error:   &report.StepError{Kind: "error", Message: err.Error()},
		})
		res.DurationMS = time.Since(start).Milliseconds()
		logMu.Lock()
		res.SUTLog = append([]string(nil), sutLog...)
		logMu.Unlock()
		return
	}

	res.Status = report.Passed
	for i, st := range p.sc.Steps {
		stepRes := &report.Step{Keyword: st.Keyword, Text: st.Text, Line: st.Line, Status: report.Skipped}
		m := p.matches[i]
		stepRes.Pattern, stepRes.Definition = m.Def.Pattern, m.Def.Source
		res.Steps = append(res.Steps, stepRes)
		if res.Status != report.Passed || ctx.Err() != nil {
			continue
		}
		stepStart := time.Now()
		tl.add("step", map[string]any{"keyword": st.Keyword, "clause": st.Clause, "text": st.Text, "line": st.Line, "definition": m.Def.Source})
		err := s.runStep(ctx, st, m.Args, m.Def, stepRes)
		stepRes.DurationMS = time.Since(stepStart).Milliseconds()
		stepRes.Assertions = s.stepAssertions
		res.Assertions += s.stepAssertions
		if err != nil {
			if ctx.Err() != nil {
				stepRes.Status = report.Skipped
				res.Status = report.Skipped
				continue
			}
			stepRes.Status = report.Failed
			res.Status = report.Failed
			tl.add("step_failed", stepRes.Error)
		} else {
			stepRes.Status = report.Passed
		}
	}

	// Hard-line vacuity check: a passing scenario must have evaluated at least one expectation.
	if res.Status == report.Passed && ctx.Err() == nil && res.Assertions == 0 {
		res.Status = report.Failed
		vacErr := &report.StepError{
			Kind:    "vacuous",
			Message: "vacuous scenario: evaluated 0 expectations (add a Then step or an expect: check)",
		}
		if len(res.Steps) > 0 {
			last := res.Steps[len(res.Steps)-1]
			last.Status = report.Failed
			last.Error = vacErr
		}
		tl.add("step_failed", vacErr)
	}

	if ctx.Err() != nil && res.Status == report.Passed {
		res.Status = report.Skipped
	}
	res.DurationMS = time.Since(start).Milliseconds()
	logMu.Lock()
	if res.Status != report.Passed {
		res.SUTLog = append([]string(nil), sutLog...)
	}
	logMu.Unlock()
}

// runStep runs the actions of a step definition and fills the step's error.
func (s *scenario) runStep(ctx context.Context, st *feature.Step, args map[string]any, def *config.StepDef, res *report.Step) (err error) {
	s.currentStep = st
	s.stepAssertions = 0
	var current *config.Action
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("internal error: %v\n%s", p, debug.Stack())
		}
		if err != nil {
			res.Error = stepError(err, current)
			if res.Error != nil && res.Error.Message != "" {
				san := s.SanitizeMismatches([]match.Mismatch{{Reason: res.Error.Message}}, nil)
				if len(san) > 0 {
					res.Error.Message = san[0].Reason
				}
			}
		}
		s.currentStep = nil
		s.currentAction = nil
		s.stepDocRaw = nil
		s.stepDocObsSeq = 0
	}()
	s.step = expr.Scope{"docstring": nil, "table": nil}
	maps.Copy(s.step, args)
	if st.DocString != nil {
		v, err := s.docString(st.DocString)
		if err != nil {
			return fmt.Errorf("doc string: %w", err)
		}
		s.step["docstring"] = v
	}
	if st.Table != nil {
		v, err := s.table(st.Table)
		if err != nil {
			return fmt.Errorf("data table: %w", err)
		}
		s.step["table"] = v
	}
	for _, a := range def.Actions {
		current = a
		s.currentAction = a
		s.timeline.add("action", map[string]any{"action": a.Name, "source": a.Source})
		if err := s.r.reg.Run(ctx, s, a); err != nil {
			return err
		}
	}
	// Hard-line vacuity check: every Then step (and And/But under Then) must evaluate >= 1 expectation.
	if st.Clause == "then" && s.stepAssertions == 0 {
		current = nil
		return &actions.ExpectationError{
			Kind:    "vacuous",
			Message: "vacuous Then step: evaluated 0 expectations (add expect:, expect.value, expect.last, or expect.response)",
		}
	}
	return nil
}

func stepError(err error, a *config.Action) *report.StepError {
	e := &report.StepError{Kind: "error", Message: err.Error()}
	if a != nil {
		e.Action, e.ActionSource = a.Name, a.Source
	}
	if f, ok := errors.AsType[*actions.ExpectationError](err); ok {
		if f.Kind != "" {
			e.Kind = f.Kind
		} else {
			e.Kind = "assertion"
		}
		e.Message = f.Message
		e.Mismatches = f.Mismatches
		for _, item := range f.Evidence {
			e.Evidence = append(e.Evidence, report.EvidenceItem{Label: item.Label, Value: item.Value})
		}
	}
	return e
}

// docString evaluates a doc string: JSON (by media type, or because it reads
// as a JSON object or list) becomes a value whose strings are templates; any
// other text is a template.
func (s *scenario) docString(ds *feature.DocString) (any, error) {
	content := ds.Content
	trimmed := strings.TrimSpace(content)
	isJSON := strings.Contains(ds.MediaType, "json")
	if isJSON || strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		v, err := actions.DecodeJSON([]byte(trimmed))
		if err == nil {
			s.stepDocRaw = v
			s.stepDocObsSeq = s.obsSeq
			return s.Eval(v)
		}
		if isJSON {
			return nil, fmt.Errorf("invalid JSON: %w", err)
		}
	}
	s.stepDocRaw = content
	s.stepDocObsSeq = s.obsSeq
	return s.Eval(content)
}

// table turns a data table into a list of maps keyed by the first row.
func (s *scenario) table(rows [][]string) (any, error) {
	if len(rows) == 0 {
		return []any{}, nil
	}
	header := rows[0]
	out := make([]any, 0, len(rows)-1)
	for _, row := range rows[1:] {
		m := map[string]any{}
		for i, cell := range row {
			v, err := s.Eval(cell)
			if err != nil {
				return nil, err
			}
			m[header[i]] = v
		}
		out = append(out, m)
	}
	return out, nil
}

func (s *scenario) scope() expr.Scope {
	sc := expr.Scope{}
	maps.Copy(sc, s.r.base)
	sc["uid"] = s.uid
	sc["now"] = time.Now().UTC()
	sc["scenario"] = s.info
	maps.Copy(sc, s.vars)
	sc["observation"] = s.lastObs
	sc["response"] = nil
	maps.Copy(sc, s.aliases)
	maps.Copy(sc, s.step)
	return sc
}

// Eval implements actions.Scenario.
func (s *scenario) Eval(raw any) (any, error) { return s.r.engine.Eval(raw, s.scope()) }

// EvalWith implements actions.Scenario.
func (s *scenario) EvalWith(raw any, extra map[string]any) (any, error) {
	sc := s.scope()
	maps.Copy(sc, extra)
	return s.r.engine.Eval(raw, sc)
}

// LastObservation implements actions.Scenario.
func (s *scenario) LastObservation() (any, []actions.EvidenceItem) {
	return s.lastObs, s.lastEv
}

// ObservationByAlias implements actions.Scenario.
func (s *scenario) ObservationByAlias(alias string) (any, []actions.EvidenceItem) {
	if s.aliases == nil {
		return nil, nil
	}
	return s.aliases[alias], s.aliasEv[alias]
}

// SetLastObservation implements actions.Scenario.
func (s *scenario) SetLastObservation(obs any, evidence []actions.EvidenceItem, alias string, sanitize func([]match.Mismatch, any) []match.Mismatch) {
	s.obsSeq++
	s.lastObs = obs
	s.lastEv = evidence
	if sanitize != nil {
		s.sanitizers = append(s.sanitizers, sanitize)
	}
	s.lastObsID = s.obsSeq
	if alias != "" {
		if s.aliases == nil {
			s.aliases = map[string]any{}
		}
		if s.aliasEv == nil {
			s.aliasEv = map[string][]actions.EvidenceItem{}
		}
		if s.aliasObsID == nil {
			s.aliasObsID = map[string]uint64{}
		}
		s.aliases[alias] = obs
		s.aliasEv[alias] = evidence
		s.aliasObsID[alias] = s.obsSeq
	}
}

// SanitizeMismatches implements actions.Scenario by applying every observation
// sanitizer accumulated during the scenario (newest first, each once).
func (s *scenario) SanitizeMismatches(ms []match.Mismatch, obs any) []match.Mismatch {
	return s.snapshotSanitizer()(ms, obs)
}

func (s *scenario) snapshotSanitizer() func([]match.Mismatch, any) []match.Mismatch {
	if len(s.sanitizers) == 0 {
		return func(ms []match.Mismatch, _ any) []match.Mismatch { return ms }
	}
	fns := append([]func([]match.Mismatch, any) []match.Mismatch(nil), s.sanitizers...)
	return func(ms []match.Mismatch, obs any) []match.Mismatch {
		out := ms
		for _, fn := range slices.Backward(fns) {
			out = fn(out, obs)
		}
		return out
	}
}

// Record implements actions.Scenario.
func (s *scenario) Record(kind string, data any) { s.timeline.add(kind, data) }

// Attach implements actions.Scenario.
func (s *scenario) Attach(name, _ string, data []byte) (string, error) {
	s.artifactSeq++
	safe := filepath.Base(name)
	if safe == "" || safe == "." || safe == "/" {
		safe = fmt.Sprintf("artifact-%02d.bin", s.artifactSeq)
	}
	artDir := filepath.Join(s.scenarioDir, "artifacts")
	if err := os.MkdirAll(artDir, 0o755); err != nil {
		return "", err
	}
	full := filepath.Join(artDir, fmt.Sprintf("%02d-%s", s.artifactSeq, safe))
	if err := os.WriteFile(full, data, 0o644); err != nil {
		return "", err
	}
	rel, err := filepath.Rel(s.r.runDir, full)
	if err != nil {
		rel = full
	}
	s.res.Artifacts = append(s.res.Artifacts, rel)
	return rel, nil
}

// RecordAssertion implements actions.Scenario.
func (s *scenario) RecordAssertion(rec actions.AssertionRecord) {
	s.stepAssertions++
	if s.r.onAssertion != nil && s.sc != nil && s.currentStep != nil {
		src := rec.ActionSource
		if src == "" && s.currentAction != nil {
			src = s.currentAction.Source
		}
		sanitize := s.snapshotSanitizer()
		scSnap := deepCloneScope(s.scope())
		eng := s.r.engine
		leafCands := func(rawLeaf any) []any {
			return extractCandidates(eng, rawLeaf, scSnap)
		}
		var selfRef bool
		var reeval func(mutated any) (any, error)
		var checkValueTautology func() (string, bool)
		if rec.Action == "expect.value" {
			selfRef, reeval, checkValueTautology = s.buildExpectValueCheck(rec.ValueRaw, rec.ExpectRaw, rec.Actual, rec.Expected, scSnap, leafCands, sanitize)
		} else if rec.ExpectRaw != nil {
			raw := rec.ExpectRaw
			norm := rec.Normalize
			targetObsID := s.lastObsID
			if rec.RebindOnlyAlias && rec.Alias != "" {
				targetObsID = s.aliasObsID[rec.Alias]
			}
			docRaw := s.activeDocRaw(targetObsID)
			rebindNames := s.scopeNamesForObservation(rec.Alias, rec.RebindOnlyAlias)
			reeval = func(mutated any) (any, error) {
				scCopy := make(expr.Scope, len(scSnap)+len(rebindNames))
				maps.Copy(scCopy, scSnap)
				for _, name := range rebindNames {
					scCopy[name] = mutated
				}
				if docRaw != nil && valueMentionsIdent(raw, "docstring") {
					reDoc, err := eng.Eval(docRaw, scCopy)
					if err != nil {
						return nil, err
					}
					scCopy["docstring"] = reDoc
				}
				v, err := eng.Eval(raw, scCopy)
				if err != nil {
					return nil, err
				}
				if norm != nil {
					v = norm(v)
				}
				return v, nil
			}
		}
		s.r.onAssertion(CapturedAssertion{
			ScenarioName:        s.sc.Name,
			ScenarioURI:         s.sc.URI,
			ScenarioLine:        s.sc.Line,
			StepText:            s.currentStep.Keyword + s.currentStep.Text,
			StepLine:            s.currentStep.Line,
			Action:              rec.Action,
			ActionSource:        src,
			Expected:            deepCloneValue(rec.Expected),
			Actual:              deepCloneValue(rec.Actual),
			SelfReferential:     selfRef,
			LeafCandidates:      leafCands,
			Sanitize:            sanitize,
			Reeval:              reeval,
			CheckValueTautology: checkValueTautology,
		})
	}
}

// buildExpectValueCheck constructs tautology and sensitivity checks for an
// expect.value assertion (recursing into aligned map/list leaves so a strict
// sibling cannot mask a self-referential leaf).
func (s *scenario) buildExpectValueCheck(valRaw, expRaw, actual, expected any, scSnap expr.Scope, leafCands func(any) []any, sanitize func([]match.Mismatch, any) []match.Mismatch) (bool, func(any) (any, error), func() (string, bool)) {
	canon := s.aliasCanonicalMap()
	if hasSameRawTemplateLeaf(valRaw, expRaw, canon) || isSelfComparisonExpr(valRaw, canon) {
		return true, nil, nil
	}
	combineLeafChecks := func(checks []func() (string, bool)) func() (string, bool) {
		return func() (string, bool) {
			var unprovenReason string
			for _, fn := range checks {
				reason, unproven := fn()
				if reason != "" && !unproven {
					return reason, false
				}
				if unproven && unprovenReason == "" {
					unprovenReason = reason
				}
			}
			if unprovenReason != "" {
				return unprovenReason, true
			}
			return "", false
		}
	}
	if valMap, ok1 := valRaw.(map[string]any); ok1 {
		if expMap, ok2 := expRaw.(map[string]any); ok2 {
			actMap, _ := actual.(map[string]any)
			eMap, _ := expected.(map[string]any)
			keys := make([]string, 0, len(expMap))
			for k := range expMap {
				if _, exists := valMap[k]; exists {
					keys = append(keys, k)
				}
			}
			sort.Strings(keys)
			var leafChecks []func() (string, bool)
			for _, k := range keys {
				// Presence-only any() slots are verified by outer container key deletion.
				if isAnyMatcher(eMap[k]) {
					continue
				}
				subSelfRef, subReeval, subCheck := s.buildExpectValueCheck(valMap[k], expMap[k], actMap[k], eMap[k], scSnap, leafCands, sanitize)
				if subSelfRef {
					return true, nil, nil
				}
				if subCheck != nil {
					leafChecks = append(leafChecks, subCheck)
				}
				if subReeval != nil {
					subExp := deepCloneValue(eMap[k])
					subAct := deepCloneValue(actMap[k])
					leafChecks = append(leafChecks, func() (string, bool) {
						return checkAssertionSensitivity(subExp, subAct, subReeval, leafCands, sanitize), false
					})
				}
			}
			if len(leafChecks) > 0 {
				return false, nil, combineLeafChecks(leafChecks)
			}
		}
	}
	if valList, ok1 := valRaw.([]any); ok1 {
		if expList, ok2 := expRaw.([]any); ok2 {
			actList, _ := actual.([]any)
			eList, _ := expected.([]any)
			var leafChecks []func() (string, bool)
			for i := 0; i < len(valList) && i < len(expList); i++ {
				var subAct, subExp any
				if i < len(actList) {
					subAct = actList[i]
				}
				if i < len(eList) {
					subExp = eList[i]
				}
				// Presence-only any() slots are verified by outer list-length checks.
				if isAnyMatcher(subExp) {
					continue
				}
				subSelfRef, subReeval, subCheck := s.buildExpectValueCheck(valList[i], expList[i], subAct, subExp, scSnap, leafCands, sanitize)
				if subSelfRef {
					return true, nil, nil
				}
				if subCheck != nil {
					leafChecks = append(leafChecks, subCheck)
				}
				if subReeval != nil {
					se := deepCloneValue(subExp)
					sa := deepCloneValue(subAct)
					leafChecks = append(leafChecks, func() (string, bool) {
						return checkAssertionSensitivity(se, sa, subReeval, leafCands, sanitize), false
					})
				}
			}
			if len(leafChecks) > 0 {
				return false, nil, combineLeafChecks(leafChecks)
			}
		}
	}
	if srcObs, names, subpath, srcObsID := s.valueSourcePath(valRaw, expRaw); srcObs != nil && len(names) > 0 {
		srcSnap := deepCloneValue(srcObs)
		docRaw := s.activeDocRaw(srcObsID)
		eng := s.r.engine
		raw := expRaw
		reeval := func(mutated any) (any, error) {
			patched := setAtPath(srcSnap, subpath, mutated)
			scCopy := make(expr.Scope, len(scSnap)+len(names))
			maps.Copy(scCopy, scSnap)
			for _, name := range names {
				scCopy[name] = patched
			}
			if docRaw != nil && valueMentionsIdent(raw, "docstring") {
				reDoc, err := eng.Eval(docRaw, scCopy)
				if err != nil {
					return nil, err
				}
				scCopy["docstring"] = reDoc
			}
			return eng.Eval(raw, scCopy)
		}
		return false, reeval, nil
	}
	if srcObs, names, srcObsID := s.valueSourceObservation(valRaw, expRaw); srcObs != nil && len(names) > 0 {
		srcSnap := deepCloneValue(srcObs)
		actualSnap := deepCloneValue(actual)
		expectedSnap := deepCloneValue(expected)
		docRaw := s.activeDocRaw(srcObsID)
		eng := s.r.engine
		extraCands := append(extractCandidates(eng, valRaw, scSnap), extractCandidates(eng, expRaw, scSnap)...)
		return false, nil, func() (string, bool) {
			return checkValueCoupledToSource(eng, scSnap, valRaw, expRaw, docRaw, actualSnap, expectedSnap, srcSnap, names, extraCands)
		}
	}
	return false, nil, nil
}

// activeDocRaw returns a cloned copy of the current step's raw doc string only
// when targetObsID already existed at step start (when docstring was evaluated).
// This prevents a read-after-write step (which makes a new request and asserts
// against a docstring referencing the prior response) from being misclassified
// as self-referential.
func (s *scenario) activeDocRaw(targetObsID uint64) any {
	if s.stepDocRaw == nil || targetObsID == 0 || targetObsID > s.stepDocObsSeq {
		return nil
	}
	return deepCloneValue(s.stepDocRaw)
}

func isAnyMatcher(v any) bool {
	m, ok := v.(*match.Matcher)
	return ok && m.Desc == "any()"
}

// aliasCanonicalMap maps every observation alias sharing an observation ID to a
// single canonical name so cross-alias self-references (response.x vs observation.x)
// compare equal.
func (s *scenario) aliasCanonicalMap() map[string]string {
	out := map[string]string{}
	if s.lastObsID != 0 {
		out["observation"] = "observation"
		for k, id := range s.aliasObsID {
			if id == s.lastObsID {
				out[k] = "observation"
			}
		}
	}
	return out
}

// deepCloneScope returns an isolated deep copy of an expression scope so later
// in-place Save mutations cannot alter snapshots captured for rapide prove.
func deepCloneScope(sc expr.Scope) expr.Scope {
	cp := make(expr.Scope, len(sc))
	for k, v := range sc {
		cp[k] = deepCloneValue(v)
	}
	return cp
}

func deepCloneValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(x))
		for k, val := range x {
			cp[k] = deepCloneValue(val)
		}
		return cp
	case []any:
		cp := make([]any, len(x))
		for i, val := range x {
			cp[i] = deepCloneValue(val)
		}
		return cp
	default:
		return v
	}
}

// scopeNamesForObservation returns every scope binding (observation and any
// alias) that currently points to the same observation instance.
func (s *scenario) scopeNamesForObservation(alias string, onlyAlias bool) []string {
	var targetID uint64
	if onlyAlias && alias != "" {
		targetID = s.aliasObsID[alias]
	} else {
		targetID = s.lastObsID
	}
	seen := map[string]bool{}
	var names []string
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	if !onlyAlias {
		add("observation")
	}
	if alias != "" {
		add(alias)
	}
	if targetID != 0 {
		if s.lastObsID == targetID {
			add("observation")
		}
		for k, id := range s.aliasObsID {
			if id == targetID {
				add(k)
			}
		}
	}
	return names
}

// valueSourcePath checks whether valRaw is a pure dotted path into observation,
// a known alias (e.g. "{{ observation.body }}"), or a saved variable also
// referenced by expRaw (e.g. value: "{{ first }}", matches: "{{ gte(first) }}").
func (s *scenario) valueSourcePath(valRaw, expRaw any) (any, []string, []string, uint64) {
	str, ok := valRaw.(string)
	if !ok {
		return nil, nil, nil, 0
	}
	trimmed := strings.TrimSpace(str)
	if !strings.HasPrefix(trimmed, "{{") || !strings.HasSuffix(trimmed, "}}") {
		return nil, nil, nil, 0
	}
	if strings.Count(trimmed, "{{") != 1 || strings.Count(trimmed, "}}") != 1 {
		return nil, nil, nil, 0
	}
	inner := strings.TrimSpace(trimmed[2 : len(trimmed)-2])
	if inner == "" {
		return nil, nil, nil, 0
	}
	parts := strings.Split(inner, ".")
	for _, p := range parts {
		if !isIdentName(p) {
			return nil, nil, nil, 0
		}
	}
	root := parts[0]
	subpath := parts[1:]
	if root == "observation" && s.lastObs != nil {
		return s.lastObs, s.scopeNamesForObservation("", false), subpath, s.lastObsID
	}
	if v, ok := s.aliases[root]; ok && v != nil {
		return v, s.scopeNamesForObservation(root, true), subpath, s.aliasObsID[root]
	}
	if v, ok := s.vars[root]; ok && v != nil && valueMentionsIdent(expRaw, root) {
		return v, []string{root}, subpath, 0
	}
	return nil, nil, nil, 0
}

func isIdentName(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if i == 0 {
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '_' {
				return false
			}
		} else if !isIdentChar(c) {
			return false
		}
	}
	return true
}

func setAtPath(src any, path []string, val any) any {
	if len(path) == 0 {
		return val
	}
	m, ok := src.(map[string]any)
	if !ok {
		return src
	}
	cp := make(map[string]any, len(m))
	maps.Copy(cp, m)
	cp[path[0]] = setAtPath(m[path[0]], path[1:], val)
	return cp
}

// valueSourceObservation checks whether an expect.value value: tree (string,
// map, or list) reads observation, a known alias, or a saved variable also
// referenced by expRaw (e.g. first.items[0] vs gte(first.items[0])).
func (s *scenario) valueSourceObservation(valRaw, expRaw any) (any, []string, uint64) {
	if valueMentionsIdent(valRaw, "observation") && s.lastObs != nil {
		return s.lastObs, s.scopeNamesForObservation("", false), s.lastObsID
	}
	for k, v := range s.aliases {
		if v != nil && valueMentionsIdent(valRaw, k) {
			return v, s.scopeNamesForObservation(k, true), s.aliasObsID[k]
		}
	}
	var varKeys []string
	for k, v := range s.vars {
		if v != nil {
			varKeys = append(varKeys, k)
		}
	}
	sort.Strings(varKeys)
	for _, k := range varKeys {
		if valueMentionsIdent(valRaw, k) && valueMentionsIdent(expRaw, k) {
			return s.vars[k], []string{k}, 0
		}
	}
	return nil, nil, 0
}

func valueMentionsIdent(v any, ident string) bool {
	switch x := v.(type) {
	case string:
		return expr.HasTemplate(x) && mentionsIdent(x, ident)
	case map[string]any:
		for _, val := range x {
			if valueMentionsIdent(val, ident) {
				return true
			}
		}
	case []any:
		for _, val := range x {
			if valueMentionsIdent(val, ident) {
				return true
			}
		}
	}
	return false
}

func mentionsIdent(s, ident string) bool {
	// Only scan inside {{ ... }} expressions, skipping quoted string literals
	// and ignoring member accesses like order.response.code.
	for i := 0; i < len(s); {
		open := strings.Index(s[i:], "{{")
		if open < 0 {
			return false
		}
		start := i + open + 2
		closeIdx := strings.Index(s[start:], "}}")
		if closeIdx < 0 {
			return false
		}
		body := s[start : start+closeIdx]
		if exprMentionsRootIdent(body, ident) {
			return true
		}
		i = start + closeIdx + 2
	}
	return false
}

func exprMentionsRootIdent(body, ident string) bool {
	var quote byte
	for i := 0; i < len(body); i++ {
		c := body[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(body) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if strings.HasPrefix(body[i:], ident) {
			end := i + len(ident)
			leftOK := i == 0 || !isIdentChar(body[i-1])
			rightOK := end == len(body) || !isIdentChar(body[end])
			if leftOK && rightOK {
				// Reject member access like order.response.
				prev := i - 1
				for prev >= 0 && (body[prev] == ' ' || body[prev] == '\t' || body[prev] == '\n' || body[prev] == '\r') {
					prev--
				}
				if prev < 0 || body[prev] != '.' {
					return true
				}
			}
		}
	}
	return false
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// hasSameRawTemplateLeaf reports whether a and b share an identical template
// expression (modulo whitespace and equivalent observation aliases) at any
// aligned position (root, map field, or list element).
func hasSameRawTemplateLeaf(a, b any, canon map[string]string) bool {
	switch va := a.(type) {
	case string:
		vb, ok := b.(string)
		if !ok || !expr.HasTemplate(va) || !expr.HasTemplate(vb) {
			return false
		}
		return canonicalTemplate(va, canon) == canonicalTemplate(vb, canon)
	case map[string]any:
		vb, ok := b.(map[string]any)
		if !ok {
			return false
		}
		for k, bv := range vb {
			if av, exists := va[k]; exists && hasSameRawTemplateLeaf(av, bv, canon) {
				return true
			}
		}
		return false
	case []any:
		vb, ok := b.([]any)
		if !ok {
			return false
		}
		for i := 0; i < len(va) && i < len(vb); i++ {
			if hasSameRawTemplateLeaf(va[i], vb[i], canon) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// isSelfComparisonExpr reports whether v is a single template comparing an
// expression to itself via ==, !=, >=, or <= (handling parenthesized forms
// such as "{{ (response.status == observation.status) }}").
func isSelfComparisonExpr(v any, canon map[string]string) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "{{") || !strings.HasSuffix(trimmed, "}}") || strings.Count(trimmed, "{{") != 1 {
		return false
	}
	inner := stripOuterParens(canonicalExpr(strings.TrimSpace(trimmed[2:len(trimmed)-2]), canon))
	for _, op := range []string{"==", "!=", ">=", "<="} {
		parts := strings.Split(inner, op)
		if len(parts) == 2 {
			lhs := stripOuterParens(strings.TrimSpace(parts[0]))
			rhs := stripOuterParens(strings.TrimSpace(parts[1]))
			if lhs != "" && lhs == rhs {
				return true
			}
		}
	}
	return false
}

func stripOuterParens(s string) string {
	for {
		s = strings.TrimSpace(s)
		if len(s) < 2 || s[0] != '(' || s[len(s)-1] != ')' {
			return s
		}
		depth := 0
		balanced := true
		for i := range len(s) - 1 {
			switch s[i] {
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 {
					balanced = false
				}
			}
			if !balanced {
				break
			}
		}
		if !balanced {
			return s
		}
		s = s[1 : len(s)-1]
	}
}

func canonicalTemplate(s string, canon map[string]string) string {
	norm := strings.Join(strings.Fields(strings.NewReplacer("{{", " {{ ", "}}", " }} ").Replace(s)), " ")
	if len(canon) == 0 {
		return norm
	}
	return canonicalExpr(norm, canon)
}

func canonicalExpr(s string, canon map[string]string) string {
	if len(canon) == 0 {
		return s
	}
	var b strings.Builder
	var quote byte
	for i := 0; i < len(s); {
		c := s[i]
		if quote != 0 {
			b.WriteByte(c)
			if c == '\\' && i+1 < len(s) {
				i++
				b.WriteByte(s[i])
			} else if c == quote {
				quote = 0
			}
			i++
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			b.WriteByte(c)
			i++
			continue
		}
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' {
			j := i + 1
			for j < len(s) && isIdentChar(s[j]) {
				j++
			}
			tok := s[i:j]
			prev := i - 1
			for prev >= 0 && (s[prev] == ' ' || s[prev] == '\t') {
				prev--
			}
			if (prev < 0 || s[prev] != '.') && canon[tok] != "" {
				b.WriteString(canon[tok])
			} else {
				b.WriteString(tok)
			}
			i = j
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

// extractCandidates collects perturbation candidates from {{ ... }} templates
// in a single assertion leaf: evaluated opposite operands of check(...)
// comparisons (!=, ==, in), quoted string literals, signed numeric literals
// (n, n±1), explicit null, and referenced scope values (scalars, maps, and
// lists + their elements).
func extractCandidates(eng *expr.Engine, v any, sc expr.Scope) []any {
	seen := map[string]bool{}
	var out []any
	add := func(c any) {
		key := fmt.Sprintf("%T:%s", c, match.Format(c))
		if !seen[key] {
			seen[key] = true
			out = append(out, c)
		}
	}
	addValue := func(val any) {
		add(val)
		switch x := val.(type) {
		case []any:
			for _, elem := range x {
				add(elem)
			}
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				add(k)
			}
		}
	}
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case string:
			if !expr.HasTemplate(t) {
				return
			}
			for i := 0; i < len(t); {
				open := strings.Index(t[i:], "{{")
				if open < 0 {
					break
				}
				start := i + open + 2
				closeIdx := strings.Index(t[start:], "}}")
				if closeIdx < 0 {
					break
				}
				body := t[start : start+closeIdx]
				// Evaluate opposite operands of check(...) comparisons via CEL
				// (handles computed operands like size(first), 'x-' + first,
				// before.body, before.headers['x-request-id'], [first.n], env.OLD).
				if eng != nil && sc != nil {
					for _, opExpr := range extractCheckOperands(body) {
						if val, err := eng.Eval("{{ "+opExpr+" }}", sc); err == nil {
							addValue(val)
						}
					}
				}
				for j := 0; j < len(body); {
					c := body[j]
					// Quoted string literals.
					if c == '\'' || c == '"' {
						q := c
						var lit strings.Builder
						j++
						for j < len(body) && body[j] != q {
							if body[j] == '\\' && j+1 < len(body) {
								j++
							}
							lit.WriteByte(body[j])
							j++
						}
						if j < len(body) {
							j++
						}
						add(lit.String())
						continue
					}
					// Numeric literals (integers and floats, including negative literals).
					if (c >= '0' && c <= '9') && (j == 0 || !isIdentChar(body[j-1])) {
						neg := false
						prev := j - 1
						for prev >= 0 && (body[prev] == ' ' || body[prev] == '\t') {
							prev--
						}
						if prev >= 0 && body[prev] == '-' {
							neg = true
						}
						k := j + 1
						isFloat := false
						for k < len(body) && ((body[k] >= '0' && body[k] <= '9') || (body[k] == '.' && !isFloat && k+1 < len(body) && body[k+1] >= '0' && body[k+1] <= '9')) {
							if body[k] == '.' {
								isFloat = true
							}
							k++
						}
						numStr := body[j:k]
						if isFloat {
							if f, err := strconv.ParseFloat(numStr, 64); err == nil {
								add(f)
								add(f + 1)
								add(f - 1)
								if neg {
									add(-f)
									add(-f + 1)
									add(-f - 1)
								}
							}
						} else if n, err := strconv.ParseInt(numStr, 10, 64); err == nil {
							add(n)
							add(n + 1)
							add(n - 1)
							if neg {
								add(-n)
								add(-n + 1)
								add(-n - 1)
							}
						}
						j = k
						continue
					}
					// Referenced scope variables / paths (e.g. null, first, vars.old,
					// before.body, before.headers['x-request-id'], first.items[0].s).
					// Never consume an unmatched ']' closing an enclosing list literal.
					if ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_') && (j == 0 || (!isIdentChar(body[j-1]) && body[j-1] != '.')) {
						k := j + 1
						for k < len(body) && isIdentChar(body[k]) {
							k++
						}
						for k < len(body) {
							if body[k] == '.' && k+1 < len(body) && ((body[k+1] >= 'a' && body[k+1] <= 'z') || (body[k+1] >= 'A' && body[k+1] <= 'Z') || body[k+1] == '_') {
								k++
								for k < len(body) && isIdentChar(body[k]) {
									k++
								}
								continue
							}
							if body[k] == '[' {
								closeBr := findMatchingBracket(body, k)
								if closeBr > k {
									k = closeBr + 1
									continue
								}
							}
							break
						}
						pathStr := body[j:k]
						if pathStr == "null" {
							add(nil)
							j = k
							continue
						}
						if sc != nil {
							if val, ok := lookupScopePathExpr(sc, pathStr); ok {
								addValue(val)
							}
						}
						j = k
						continue
					}
					j++
				}
				i = start + closeIdx + 2
			}
		case map[string]any:
			for _, val := range t {
				walk(val)
			}
		case []any:
			for _, val := range t {
				walk(val)
			}
		}
	}
	walk(v)
	return out
}

// extractCheckOperands parses check(<pred>) inside a CEL template body and
// returns the opposite-side operand expressions for !=, ==, and in comparisons
// involving '_' (recursing through top-level && / || clauses and negated groups).
func extractCheckOperands(body string) []string {
	trimmed := strings.TrimSpace(body)
	if !strings.HasPrefix(trimmed, "check(") || !strings.HasSuffix(trimmed, ")") {
		return nil
	}
	inner := strings.TrimSpace(trimmed[len("check(") : len(trimmed)-1])
	var out []string
	var visit func(string)
	visit = func(exprStr string) {
		for _, clause := range splitTopLevelLogical(exprStr) {
			c := stripOuterParens(clause)
			for strings.HasPrefix(c, "!") {
				c = stripOuterParens(strings.TrimSpace(c[1:]))
			}
			if sub := splitTopLevelLogical(c); len(sub) > 1 {
				visit(c)
				continue
			}
			for _, op := range []string{"!=", "==", " in "} {
				lhs, rhs, ok := splitTopLevelOp(c, op)
				if !ok {
					continue
				}
				lhs = stripOuterParens(lhs)
				rhs = stripOuterParens(rhs)
				if lhs == "_" && rhs != "" && rhs != "_" {
					out = append(out, rhs)
				} else if rhs == "_" && lhs != "" && lhs != "_" {
					out = append(out, lhs)
				}
				break
			}
		}
	}
	visit(inner)
	return out
}

func splitTopLevelLogical(s string) []string {
	var parts []string
	depth := 0
	var quote byte
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case '&', '|':
			if depth == 0 && i+1 < len(s) && s[i+1] == c {
				parts = append(parts, strings.TrimSpace(s[start:i]))
				i++
				start = i + 1
			}
		}
	}
	parts = append(parts, strings.TrimSpace(s[start:]))
	return parts
}

func splitTopLevelOp(s, op string) (string, string, bool) {
	depth := 0
	var quote byte
	for i := 0; i <= len(s)-len(op); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
			continue
		case '(', '[', '{':
			depth++
			continue
		case ')', ']', '}':
			depth--
			continue
		}
		if depth == 0 && strings.HasPrefix(s[i:], op) {
			return strings.TrimSpace(s[:i]), strings.TrimSpace(s[i+len(op):]), true
		}
	}
	return "", "", false
}

func findMatchingBracket(s string, open int) int {
	var quote byte
	for i := open + 1; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == ']' {
			return i
		}
	}
	return -1
}

func lookupScopePathExpr(sc expr.Scope, path string) (any, bool) {
	if path == "" {
		return nil, false
	}
	var cur any = map[string]any(sc)
	for i := 0; i < len(path); {
		if path[i] == '.' {
			i++
			continue
		}
		if path[i] == '[' {
			end := findMatchingBracket(path, i)
			if end < 0 {
				return nil, false
			}
			inner := strings.TrimSpace(path[i+1 : end])
			if len(inner) >= 2 && ((inner[0] == '\'' && inner[len(inner)-1] == '\'') || (inner[0] == '"' && inner[len(inner)-1] == '"')) {
				key := inner[1 : len(inner)-1]
				m, ok := cur.(map[string]any)
				if !ok {
					return nil, false
				}
				next, ok := m[key]
				if !ok {
					return nil, false
				}
				cur = next
			} else {
				idx, err := strconv.Atoi(inner)
				if err != nil {
					return nil, false
				}
				list, ok := cur.([]any)
				if !ok || idx < 0 || idx >= len(list) {
					return nil, false
				}
				cur = list[idx]
			}
			i = end + 1
			continue
		}
		j := i
		for j < len(path) && path[j] != '.' && path[j] != '[' {
			j++
		}
		key := path[i:j]
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, ok := m[key]
		if !ok {
			return nil, false
		}
		cur = next
		i = j
	}
	return cur, true
}

// AddGap implements actions.Scenario.
func (s *scenario) AddGap(msg string) {
	s.res.Gaps = append(s.res.Gaps, msg)
	s.r.recordGap(msg)
}

// AddCoverage implements actions.Scenario.
func (s *scenario) AddCoverage(surface, id string) {
	s.r.recordCoverage(surface, id)
}

// Context implements actions.Scenario.
func (s *scenario) Context() actions.RunContext {
	sutMap, _ := s.r.base["sut"].(map[string]any)
	return actions.RunContext{
		RunID:        s.r.rep.RunID,
		Seed:         s.r.rep.Seed,
		UID:          s.uid,
		TraceID:      s.traceID,
		Traceparent:  s.traceparent,
		Scenario:     s.info,
		ProjectRoot:  s.r.cfg.ProjectRoot,
		RunDir:       s.r.runDir,
		ScenarioDir:  s.scenarioDir,
		SUT:          sutMap,
		Participants: s.r.participantsScope,
		Proxies:      s.r.proxiesScope,
	}
}

// Save implements actions.Scenario: target is a name followed by .field or
// [expression] parts, e.g. orders[customer].id.
func (s *scenario) Save(target string, value any) error {
	root, rest, err := splitTarget(target)
	if err != nil {
		return fmt.Errorf("save target %q: %w", target, err)
	}
	if isReserved(root) {
		return fmt.Errorf("save target %q: %s is set by rapide and cannot be saved to", target, root)
	}
	if len(rest) == 0 {
		s.vars[root] = value
		return nil
	}
	keys := make([]string, len(rest))
	for i, part := range rest {
		if !part.isExpr {
			keys[i] = part.text
			continue
		}
		v, err := s.r.engine.EvalString("{{ "+part.text+" }}", s.scope())
		if err != nil {
			return fmt.Errorf("save target %q: %w", target, err)
		}
		k, err := expr.Text(v)
		if err != nil {
			return fmt.Errorf("save target %q: %w", target, err)
		}
		keys[i] = k
	}
	node, ok := s.vars[root].(map[string]any)
	if !ok {
		if s.vars[root] != nil {
			return fmt.Errorf("save target %q: %s is not a map", target, root)
		}
		node = map[string]any{}
		s.vars[root] = node
	}
	for _, k := range keys[:len(keys)-1] {
		next, ok := node[k].(map[string]any)
		if !ok {
			if node[k] != nil {
				return fmt.Errorf("save target %q: %s is not a map", target, k)
			}
			next = map[string]any{}
			node[k] = next
		}
		node = next
	}
	node[keys[len(keys)-1]] = value
	return nil
}

type targetPart struct {
	text   string
	isExpr bool
}

func splitTarget(t string) (string, []targetPart, error) {
	t = strings.TrimSpace(t)
	i := 0
	for i < len(t) && (t[i] == '_' || t[i] >= 'a' && t[i] <= 'z' || t[i] >= 'A' && t[i] <= 'Z' || i > 0 && t[i] >= '0' && t[i] <= '9') {
		i++
	}
	if i == 0 {
		return "", nil, errors.New("must start with a variable name")
	}
	root := t[:i]
	var parts []targetPart
	for i < len(t) {
		switch t[i] {
		case '.':
			j := i + 1
			for j < len(t) && t[j] != '.' && t[j] != '[' {
				j++
			}
			if j == i+1 {
				return "", nil, errors.New("empty field name")
			}
			parts = append(parts, targetPart{text: t[i+1 : j]})
			i = j
		case '[':
			depth, j := 0, i
			var quote byte
			for ; j < len(t); j++ {
				c := t[j]
				if quote != 0 {
					switch c {
					case '\\':
						j++
					case quote:
						quote = 0
					}
					continue
				}
				switch c {
				case '\'', '"':
					quote = c
				case '[':
					depth++
				case ']':
					depth--
				}
				if depth == 0 {
					break
				}
			}
			if j >= len(t) {
				return "", nil, errors.New("missing ]")
			}
			parts = append(parts, targetPart{text: t[i+1 : j], isExpr: true})
			i = j + 1
		default:
			return "", nil, fmt.Errorf("unexpected %q", t[i:])
		}
	}
	return root, parts, nil
}

// timeline writes a scenario's events as JSON lines.
type timeline struct {
	mu    sync.Mutex
	f     *os.File
	enc   *json.Encoder
	start time.Time
}

func newTimeline(path string, start time.Time) *timeline {
	tl := &timeline{start: start}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return tl
	}
	f, err := os.Create(path)
	if err != nil {
		return tl
	}
	tl.f, tl.enc = f, json.NewEncoder(f)
	return tl
}

func (t *timeline) add(kind string, data any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.enc == nil {
		return
	}
	ms := time.Since(t.start).Milliseconds()
	if err := t.enc.Encode(map[string]any{"t_ms": ms, "type": kind, "data": data}); err != nil {
		// An event that JSON cannot hold must leave a trace, not disappear.
		lost := struct {
			MS    int64  `json:"t_ms"`
			Type  string `json:"type"`
			Error string `json:"error"`
		}{ms, kind, err.Error()}
		if t.enc.Encode(lost) != nil {
			t.enc = nil // The file itself cannot be written.
		}
	}
}

func (t *timeline) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.f != nil {
		t.f.Close()
		t.f, t.enc = nil, nil
	}
}
