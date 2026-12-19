package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/Carglass/rapide/internal/actions"
	"github.com/Carglass/rapide/internal/config"
	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/feature"
	"github.com/Carglass/rapide/internal/report"
	"github.com/Carglass/rapide/internal/sut"
)

// run is the state of one run.
type run struct {
	cfg      *config.Config
	rep      *report.Report
	runDir   string
	out      *report.Printer
	engine   *expr.Engine
	base     expr.Scope // variables every expression sees
	sutURL   string
	proc     *sut.Process
	freshDir string
}

// reserved names cannot be saved to: expressions always define them.
var reserved = map[string]bool{
	"vars": true, "sut": true, "env": true, "project": true, "run": true,
	"uid": true, "now": true, "scenario": true, "response": true, "docstring": true, "table": true,
}

func (r *run) execute(ctx context.Context, plan []*planned) int {
	env := map[string]any{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	r.base = expr.Scope{
		"vars":    r.cfg.Vars,
		"env":     env,
		"project": map[string]any{"root": r.cfg.ProjectRoot},
		"run":     map[string]any{"id": r.rep.RunID, "dir": r.runDir},
		"sut":     map[string]any{},
	}

	if r.cfg.SUT != nil {
		err := r.startSUT(ctx)
		defer r.stopSUT()
		if err != nil {
			e := &report.RunError{Kind: "sut", Message: err.Error()}
			if r.rep.SUT != nil {
				e.Command = r.out.Command(r.rep.SUT.Command) + "  (in " + r.out.Abs(r.rep.SUT.Dir) + ")"
			}
			if r.proc != nil {
				e.SUTLog = r.proc.Tail(30)
			}
			r.rep.Error = e
			r.rep.Status = report.Errored
			r.out.RunError(e, r.runDir)
			if ctx.Err() != nil {
				return ExitInterrupted
			}
			return ExitSUT
		}
		r.out.SUTReady(r.rep.SUT)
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
		if r.proc != nil {
			if exited, exitCode := r.proc.Exited(); exited {
				c := exitCode
				r.rep.SUT.ExitCode = &c
				stopReason = fmt.Sprintf("the SUT exited with code %d", exitCode)
				fmt.Fprintf(r.out.W, "\nSUT EXITED  with code %d during %q: the remaining scenarios are skipped\n", exitCode, p.sc.Name)
			}
		}
	}
	return code
}

func skipAll(res *report.Scenario, sc *feature.Scenario) {
	res.Status = report.Skipped
	for _, st := range sc.Steps {
		res.Steps = append(res.Steps, &report.Step{Keyword: st.Keyword, Text: st.Text, Line: st.Line, Status: report.Skipped})
	}
}

func (r *run) stopSUT() {
	if r.proc != nil {
		r.proc.Stop(5 * time.Second)
	}
	if r.freshDir != "" {
		_ = os.RemoveAll(r.freshDir)
	}
}

// scenario is the state of one running scenario; it implements actions.Scenario.
type scenario struct {
	r        *run
	uid      string
	info     map[string]any
	vars     map[string]any // values saved by steps
	response *actions.Response
	step     expr.Scope // the current step's parameters, docstring and table
	timeline *timeline
}

func (r *run) runScenario(ctx context.Context, index int, p *planned, res *report.Scenario) {
	start := time.Now()
	dir := filepath.Join("scenarios", fmt.Sprintf("%02d-%s", index+1, slug(p.sc.Feature+" "+p.sc.Name)))
	res.Timeline = filepath.Join(dir, "timeline.jsonl")
	tl := newTimeline(filepath.Join(r.runDir, res.Timeline), start)
	defer tl.close()

	// SUT output lines are collected apart from res, so a line that arrives
	// late cannot touch the result while it is printed.
	var logMu sync.Mutex
	var sutLog []string
	if r.proc != nil {
		r.proc.OnLine(func(line string) {
			logMu.Lock()
			sutLog = append(sutLog, line)
			logMu.Unlock()
			tl.add("sut_log", map[string]any{"line": line})
		})
	}

	tags := make([]any, len(p.sc.Tags))
	for i, t := range p.sc.Tags {
		tags[i] = t
	}
	s := &scenario{
		r:        r,
		uid:      uid(r.rep.Seed, p.sc.URI, p.sc.Line),
		info:     map[string]any{"name": p.sc.Name, "feature": p.sc.Feature, "tags": tags},
		vars:     map[string]any{"request_headers": map[string]any{}},
		timeline: tl,
	}
	tl.add("scenario", map[string]any{"name": p.sc.Name, "uri": p.sc.URI, "line": p.sc.Line, "uid": s.uid})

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
		tl.add("step", map[string]any{"keyword": st.Keyword, "text": st.Text, "line": st.Line, "definition": m.Def.Source})
		err := s.runStep(ctx, st, m.Args, m.Def, stepRes)
		stepRes.DurationMS = time.Since(stepStart).Milliseconds()
		if err != nil {
			stepRes.Status = report.Failed
			res.Status = report.Failed
			tl.add("step_failed", stepRes.Error)
		} else {
			stepRes.Status = report.Passed
		}
	}
	if ctx.Err() != nil && res.Status == report.Passed {
		res.Status = report.Skipped
	}
	res.DurationMS = time.Since(start).Milliseconds()
	if r.proc != nil {
		r.proc.OnLine(nil)
	}
	logMu.Lock()
	if res.Status != report.Passed {
		res.SUTLog = append([]string(nil), sutLog...)
	}
	logMu.Unlock()
}

// runStep runs the actions of a step definition and fills the step's error.
func (s *scenario) runStep(ctx context.Context, st *feature.Step, args map[string]any, def *config.StepDef, res *report.Step) (err error) {
	var current *config.Action
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("internal error: %v\n%s", p, debug.Stack())
		}
		if err != nil {
			res.Error = stepError(err, current)
		}
	}()
	s.step = expr.Scope{"docstring": nil, "table": nil}
	for k, v := range args {
		s.step[k] = v
	}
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
		s.timeline.add("action", map[string]any{"action": a.Name, "source": a.Source})
		if err := actions.Run(ctx, s, a); err != nil {
			return err
		}
	}
	return nil
}

func stepError(err error, a *config.Action) *report.StepError {
	e := &report.StepError{Kind: "error", Message: err.Error()}
	if a != nil {
		e.Action, e.ActionSource = a.Name, a.Source
	}
	var f *actions.Failure
	if errors.As(err, &f) {
		e.Kind = "assertion"
		e.Message = f.Message
		e.Mismatches = f.Mismatches
		e.Exchange = f.Exchange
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
			return s.Eval(v)
		}
		if isJSON {
			return nil, fmt.Errorf("invalid JSON: %w", err)
		}
	}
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
	for k, v := range s.r.base {
		sc[k] = v
	}
	sc["uid"] = s.uid
	sc["now"] = time.Now().UTC()
	sc["scenario"] = s.info
	for k, v := range s.vars {
		sc[k] = v
	}
	sc["response"] = nil
	if s.response != nil {
		sc["response"] = s.response.Value()
	}
	for k, v := range s.step {
		sc[k] = v
	}
	return sc
}

// Eval implements actions.Scenario.
func (s *scenario) Eval(raw any) (any, error) { return s.r.engine.Eval(raw, s.scope()) }

// Response implements actions.Scenario.
func (s *scenario) Response() *actions.Response { return s.response }

// SetResponse implements actions.Scenario.
func (s *scenario) SetResponse(r *actions.Response) { s.response = r }

// SUTURL implements actions.Scenario.
func (s *scenario) SUTURL() string { return s.r.sutURL }

// Record implements actions.Scenario.
func (s *scenario) Record(kind string, data any) { s.timeline.add(kind, data) }

// Save implements actions.Scenario: target is a name followed by .field or
// [expression] parts, e.g. orders[customer].id.
func (s *scenario) Save(target string, value any) error {
	root, rest, err := splitTarget(target)
	if err != nil {
		return fmt.Errorf("save target %q: %w", target, err)
	}
	if reserved[root] {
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
					if c == '\\' {
						j++
					} else if c == quote {
						quote = 0
					}
					continue
				}
				if c == '\'' || c == '"' {
					quote = c
				} else if c == '[' {
					depth++
				} else if c == ']' {
					depth--
					if depth == 0 {
						break
					}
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
	_ = t.enc.Encode(map[string]any{"t_ms": time.Since(t.start).Milliseconds(), "type": kind, "data": data})
}

func (t *timeline) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.f != nil {
		t.f.Close()
		t.f, t.enc = nil, nil
	}
}
