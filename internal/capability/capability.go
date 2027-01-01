// Package capability implements rapide's language-neutral stdio JSON-RPC 2.0
// capability protocol.
//
// Capabilities are project-local executables (in TypeScript, Python, Go, Bash,
// etc.) that act and observe on behalf of a project. Every capability declares
// a static manifest so rapide check validates all invocations before anything
// runs, and every invocation obeys the hard-line observation-only contract:
// capabilities return structured observations, events, artifacts, evidence,
// gaps, and coverage — NEVER pass/fail verdicts.
package capability

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Carglass/rapide/internal/actions"
	"github.com/Carglass/rapide/internal/config"
	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/match"
	"github.com/Carglass/rapide/internal/sut"
)

// ProtocolVersion is the current capability wire protocol version.
const ProtocolVersion = 1

// RetryableErrorCode is the JSON-RPC error code a capability may return when
// an observation attempt failed transiently and should be retried under within:.
const RetryableErrorCode = -32001

// isEnvelopeKey reports whether key may appear at the top level of an invoke JSON-RPC result envelope. Any other key
// (especially verdict-shaped keys like "passed", "pass", "ok", "failed") is
// rejected by the kernel.
func isEnvelopeKey(key string) bool {
	switch key {
	case "observation", "events", "artifacts", "evidence", "gaps", "coverage":
		return true
	default:
		return false
	}
}

func isVerdictKey(key string) bool {
	switch key {
	case "passed", "pass", "ok", "failed", "verdict", "success":
		return true
	default:
		return false
	}
}

// Manifest is returned by a capability's "manifest" JSON-RPC method.
type Manifest struct {
	ProtocolVersion int             `json:"protocol_version"`
	Name            string          `json:"name"`
	Description     string          `json:"description,omitempty"`
	Lifecycle       string          `json:"lifecycle,omitempty"` // "oneshot" (default), "scenario", "run"
	Actions         []ActionDecl    `json:"actions"`
	RawJSON         json.RawMessage `json:"-"`
	Hash            string          `json:"-"`
}

// ActionDecl describes one action exposed by a capability.
type ActionDecl struct {
	Name        string               `json:"name"`
	Description string               `json:"description,omitempty"`
	Params      map[string]ParamDecl `json:"params,omitempty"`
	Returns     string               `json:"returns,omitempty"`
}

// ParamDecl describes one parameter in a capability action manifest.
type ParamDecl struct {
	Type        string `json:"type,omitempty"`
	Required    bool   `json:"required,omitempty"`
	Description string `json:"description,omitempty"`
}

// Loaded is a discovered capability ready to validate and run.
type Loaded struct {
	Config     *config.Capability
	Manifest   *Manifest
	ScriptHash string

	projectRoot string
	engine      *expr.Engine

	mu        sync.Mutex
	runDir    string
	baseScope expr.Scope
	faultEnv  map[string]string
	onLog     func(capName, line string)
	proc      *rpcProc
	freshDir  string
}

// Manager owns all capabilities declared in a configuration.
type Manager struct {
	Caps []*Loaded
}

// Load discovers manifests for all capabilities declared in cfg and registers
// their actions in reg. Errors are collected with file:line positions.
func Load(ctx context.Context, cfg *config.Config, reg *actions.Registry, engine *expr.Engine, baseScope expr.Scope) (*Manager, config.Errors) {
	mgr := &Manager{}
	var errs config.Errors
	for _, cc := range cfg.Capabilities {
		if len(cc.Command) == 0 {
			// Already reported as a config error during Load.
			reg.MarkUnavailable(cc.Name)
			continue
		}
		if ctx.Err() != nil {
			errs = append(errs, &config.Error{Source: cc.Source, Msg: ctx.Err().Error()})
			break
		}
		loaded, err := loadOne(ctx, cfg, cc, engine, baseScope)
		if err != nil {
			errs = append(errs, &config.Error{Source: cc.Source, Msg: fmt.Sprintf("capability %q: %v", cc.Name, err)})
			reg.MarkUnavailable(cc.Name)
			continue
		}
		for _, decl := range loaded.Manifest.Actions {
			spec := loaded.buildSpec(decl)
			if err := reg.Register(spec); err != nil {
				errs = append(errs, &config.Error{Source: cc.Source, Msg: fmt.Sprintf("capability %q: %v", cc.Name, err)})
			}
		}
		mgr.Caps = append(mgr.Caps, loaded)
	}
	return mgr, errs
}

func isParamType(name string) bool {
	switch name {
	case "", "any", "string", "int", "number", "bool", "object", "array", "duration":
		return true
	default:
		return false
	}
}

func loadOne(ctx context.Context, cfg *config.Config, cc *config.Capability, engine *expr.Engine, baseScope expr.Scope) (*Loaded, error) {
	cmdArgs, dir, env, freshDir, err := resolveLaunch(cfg.ProjectRoot, cc, engine, baseScope, nil, true)
	if freshDir != "" {
		defer func() { _ = os.RemoveAll(freshDir) }()
	}
	if err != nil {
		return nil, err
	}
	timeout := cc.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	mctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	p, err := startRPC(cmdArgs, dir, env, "", nil)
	if err != nil {
		return nil, fmt.Errorf("could not start %s: %w", strings.Join(cmdArgs, " "), err)
	}
	defer p.close(2 * time.Second)

	raw, err := p.call(mctx, "manifest", map[string]any{})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			err = fmt.Errorf("manifest timed out after %s (set capabilities.%s.timeout to increase)", timeout, cc.Name)
		}
		if summary := p.stderrSummary(); summary != "" {
			return nil, fmt.Errorf("manifest call failed: %w\nstderr:\n%s", err, summary)
		}
		return nil, fmt.Errorf("manifest call failed: %w", err)
	}

	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("invalid manifest JSON: %w", err)
	}
	if m.ProtocolVersion != ProtocolVersion {
		return nil, fmt.Errorf("unsupported protocol_version %d (expected %d)", m.ProtocolVersion, ProtocolVersion)
	}
	if m.Name != "" && m.Name != cc.Name {
		return nil, fmt.Errorf("manifest name %q does not match declared capability name %q", m.Name, cc.Name)
	}
	if m.Lifecycle == "" {
		m.Lifecycle = "oneshot"
	}
	switch m.Lifecycle {
	case "oneshot", "scenario", "run":
	default:
		return nil, fmt.Errorf("invalid lifecycle %q (expected oneshot, scenario, or run)", m.Lifecycle)
	}
	if len(m.Actions) == 0 {
		return nil, errors.New("manifest declares no actions")
	}
	prefix := cc.Name + "."
	for _, a := range m.Actions {
		if a.Name == "" {
			return nil, errors.New("manifest contains an action with an empty name")
		}
		if !strings.HasPrefix(a.Name, prefix) {
			return nil, fmt.Errorf("action %q must start with %q", a.Name, prefix)
		}
		for pname, pdecl := range a.Params {
			if actions.IsUniversalModifier(pname) {
				return nil, fmt.Errorf("action %q declares reserved modifier parameter %q (expect, within, for, save are kernel-owned)", a.Name, pname)
			}
			if !isParamType(pdecl.Type) {
				return nil, fmt.Errorf("action %q param %q has unknown type %q (expected string, int, number, bool, object, array, duration, or any)", a.Name, pname, pdecl.Type)
			}
		}
	}
	m.RawJSON = raw
	sum := sha256.Sum256(raw)
	m.Hash = "sha256:" + hex.EncodeToString(sum[:])

	return &Loaded{
		Config:      cc,
		Manifest:    &m,
		ScriptHash:  hashCapabilitySource(cfg.ProjectRoot, dir, cmdArgs),
		projectRoot: cfg.ProjectRoot,
		engine:      engine,
		baseScope:   baseScope,
	}, nil
}

// PrepareRun binds runtime directories, participant/proxy scope, fault env,
// and log hooks before scenarios execute, and starts lifecycle:"run" capabilities.
func (m *Manager) PrepareRun(runDir string, baseScope expr.Scope, faultEnv map[string]string, onLog func(capName, line string)) error {
	if m == nil {
		return nil
	}
	for _, c := range m.Caps {
		c.mu.Lock()
		c.runDir = runDir
		c.baseScope = baseScope
		c.faultEnv = faultEnv
		c.onLog = onLog
		c.mu.Unlock()
		if c.Manifest.Lifecycle == "run" {
			if err := c.ensureStarted(); err != nil {
				return fmt.Errorf("capability %q: %w", c.Config.Name, err)
			}
		}
	}
	return nil
}

// BeforeScenario restarts any exited lifecycle:"run" capability and sends a
// reset request before each scenario.
func (m *Manager) BeforeScenario(ctx context.Context, scInfo map[string]any) error {
	if m == nil {
		return nil
	}
	for _, c := range m.Caps {
		if c.Manifest.Lifecycle != "run" {
			continue
		}
		if err := c.ensureStarted(); err != nil {
			return fmt.Errorf("capability %q restart: %w", c.Config.Name, err)
		}
		c.mu.Lock()
		p := c.proc
		c.mu.Unlock()
		if p == nil {
			continue
		}
		resetTimeout := c.Config.Timeout
		if resetTimeout <= 0 {
			resetTimeout = 30 * time.Second
		}
		rctx, cancel := context.WithTimeout(ctx, resetTimeout)
		_, err := p.call(rctx, "reset", map[string]any{"scenario": scInfo})
		cancel()
		var re *rpcError
		if err != nil && (!errors.As(err, &re) || re.Code != -32601) {
			if !errors.As(err, &re) {
				c.stopProc()
			}
			return fmt.Errorf("capability %q reset: %w", c.Config.Name, err)
		}
	}
	return nil
}

// AfterScenario stops any lifecycle:"scenario" capability processes.
func (m *Manager) AfterScenario() {
	if m == nil {
		return
	}
	for _, c := range m.Caps {
		if c.Manifest.Lifecycle == "scenario" {
			c.stopProc()
		}
	}
}

// Close stops all running capability processes cleanly in reverse order.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	for _, v := range slices.Backward(m.Caps) {
		v.stopProc()
	}
}

func (c *Loaded) buildSpec(decl ActionDecl) *actions.Spec {
	paramNames := make([]string, 0, len(decl.Params))
	for k := range decl.Params {
		paramNames = append(paramNames, k)
	}
	sort.Strings(paramNames)
	params := make([]actions.ParamSpec, 0, len(paramNames))
	for _, name := range paramNames {
		pd := decl.Params[name]
		typ := pd.Type
		if typ == "" {
			typ = "any"
		}
		params = append(params, actions.ParamSpec{
			Name:        name,
			Type:        typ,
			Required:    pd.Required,
			Description: pd.Description,
		})
	}
	actionName := decl.Name
	return &actions.Spec{
		Name:        actionName,
		Source:      "capability:" + c.Config.Name,
		Description: decl.Description,
		Params:      params,
		Returns:     decl.Returns,
		Observes:    true,
		Observe: func(ctx context.Context, sc actions.Scenario, rawParams map[string]any) (*actions.Result, error) {
			return c.invoke(ctx, sc, actionName, params, rawParams)
		},
	}
}

func (c *Loaded) invoke(ctx context.Context, sc actions.Scenario, actionName string, paramSpecs []actions.ParamSpec, rawParams map[string]any) (*actions.Result, error) {
	evaluated, err := sc.Eval(rawParams)
	if err != nil {
		return nil, err
	}
	if err := rejectMatchers(evaluated, actionName); err != nil {
		return nil, err
	}
	paramsMap, _ := evaluated.(map[string]any)
	if paramsMap == nil {
		paramsMap = map[string]any{}
	}
	for _, ps := range paramSpecs {
		val, present := paramsMap[ps.Name]
		if ps.Required && !present {
			return nil, fmt.Errorf("%s: %s is required", actionName, ps.Name)
		}
		if present {
			if err := actions.ValidateValueType(ps, val); err != nil {
				return nil, fmt.Errorf("%s: %w", actionName, err)
			}
		}
	}

	timeout := c.Config.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ictx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var p *rpcProc
	if c.Manifest.Lifecycle == "oneshot" {
		scope, fenv := c.runtimeConfig()
		cmdArgs, dir, env, freshDir, err := resolveLaunch(c.projectRoot, c.Config, c.engine, scope, fenv, false)
		if err != nil {
			return nil, err
		}
		logPath := ""
		c.mu.Lock()
		if c.runDir != "" {
			logPath = filepath.Join(c.runDir, "cap-"+c.Config.Name+".log")
		}
		onLog := c.onLog
		c.mu.Unlock()
		var lineFn func(string)
		if onLog != nil {
			name := c.Config.Name
			lineFn = func(line string) { onLog(name, line) }
		}
		p, err = startRPC(cmdArgs, dir, env, logPath, lineFn)
		if err != nil {
			if freshDir != "" {
				_ = os.RemoveAll(freshDir)
			}
			return nil, fmt.Errorf("starting capability %q: %w", c.Config.Name, err)
		}
		defer func() {
			p.close(2 * time.Second)
			if freshDir != "" {
				_ = os.RemoveAll(freshDir)
			}
		}()
	} else {
		if err := c.ensureStarted(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		p = c.proc
		c.mu.Unlock()
	}

	payload := map[string]any{
		"action":  actionName,
		"params":  paramsMap,
		"context": sc.Context(),
	}
	raw, err := p.call(ictx, "invoke", payload)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			err = fmt.Errorf("timed out after %s (set capabilities.%s.timeout to increase)", timeout, c.Config.Name)
		}
		var re *rpcError
		isRPC := errors.As(err, &re)
		// Discard persistent process on any transport/framing/timeout error (not
		// only when exited() is already true) so EOF races or stray output lines
		// never poison subsequent scenarios.
		if c.Manifest.Lifecycle != "oneshot" && !isRPC {
			c.stopProc()
		}
		if isRPC && re.Code == RetryableErrorCode {
			return nil, &actions.ObserveError{Err: fmt.Errorf("%s: %w", actionName, err)}
		}
		if summary := p.stderrSummary(); summary != "" {
			return nil, fmt.Errorf("%s: %w\nstderr:\n%s", actionName, err, summary)
		}
		return nil, fmt.Errorf("%s: %w", actionName, err)
	}
	return decodeInvokeResult(c.Config.Name, raw)
}

func (c *Loaded) runtimeConfig() (expr.Scope, map[string]string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.baseScope, c.faultEnv
}

func (c *Loaded) ensureStarted() error {
	c.mu.Lock()
	if c.proc != nil && !c.proc.exited() {
		c.mu.Unlock()
		return nil
	}
	oldProc := c.proc
	oldFresh := c.freshDir
	c.proc = nil
	c.freshDir = ""
	scope := c.baseScope
	fenv := c.faultEnv
	runDir := c.runDir
	onLog := c.onLog
	c.mu.Unlock()

	if oldProc != nil {
		oldProc.close(2 * time.Second)
	}
	if oldFresh != "" {
		_ = os.RemoveAll(oldFresh)
	}

	cmdArgs, dir, env, freshDir, err := resolveLaunch(c.projectRoot, c.Config, c.engine, scope, fenv, false)
	if err != nil {
		return err
	}
	logPath := ""
	if runDir != "" {
		logPath = filepath.Join(runDir, "cap-"+c.Config.Name+".log")
	}
	var lineFn func(string)
	if onLog != nil {
		name := c.Config.Name
		lineFn = func(line string) { onLog(name, line) }
	}
	p, err := startRPC(cmdArgs, dir, env, logPath, lineFn)
	if err != nil {
		if freshDir != "" {
			_ = os.RemoveAll(freshDir)
		}
		return err
	}
	c.mu.Lock()
	c.proc = p
	c.freshDir = freshDir
	c.mu.Unlock()
	return nil
}

func (c *Loaded) stopProc() {
	c.mu.Lock()
	p := c.proc
	fresh := c.freshDir
	c.proc = nil
	c.freshDir = ""
	c.mu.Unlock()
	if p != nil {
		p.close(3 * time.Second)
	}
	if fresh != "" {
		_ = os.RemoveAll(fresh)
	}
}

// decodeInvokeResult enforces the hard-line observation-only contract on the
// wire result envelope returned by a capability.
func decodeInvokeResult(capName string, raw json.RawMessage) (*actions.Result, error) {
	decoded, err := actions.DecodeJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("capability %q returned invalid JSON result: %w", capName, err)
	}
	envelope, ok := decoded.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("capability %q invoke result must be a JSON object", capName)
	}
	// Hard-line check: reject verdict keys or any undocumented top-level key.
	keys := make([]string, 0, len(envelope))
	for k := range envelope {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if isVerdictKey(k) {
			return nil, fmt.Errorf("capability %q returned forbidden key %q: capabilities return observations, never verdicts", capName, k)
		}
		if !isEnvelopeKey(k) {
			return nil, fmt.Errorf("capability %q returned unknown result key %q (allowed: observation, events, artifacts, evidence, gaps, coverage)", capName, k)
		}
	}

	res := &actions.Result{Observation: envelope["observation"]}

	if rawVal, present := envelope["events"]; present && rawVal != nil {
		rawEvents, ok := rawVal.([]any)
		if !ok {
			return nil, fmt.Errorf("capability %q: events must be a list of {kind, data} objects", capName)
		}
		for _, item := range rawEvents {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("capability %q: each event must be an object with a string kind", capName)
			}
			kind, ok := m["kind"].(string)
			if !ok || strings.TrimSpace(kind) == "" {
				return nil, fmt.Errorf("capability %q: each event requires a non-empty string kind", capName)
			}
			res.Events = append(res.Events, actions.Event{Kind: kind, Data: m["data"]})
		}
	}

	if rawVal, present := envelope["artifacts"]; present && rawVal != nil {
		rawArtifacts, ok := rawVal.([]any)
		if !ok {
			return nil, fmt.Errorf("capability %q: artifacts must be a list of {name, media_type?, text|base64} objects", capName)
		}
		for _, item := range rawArtifacts {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("capability %q: each artifact must be an object with name and base64 or text", capName)
			}
			for k := range m {
				switch k {
				case "name", "media_type", "base64", "text":
				default:
					return nil, fmt.Errorf("capability %q artifact: unknown key %q (expected name, media_type, and base64 or text)", capName, k)
				}
			}
			name, _ := m["name"].(string)
			if strings.TrimSpace(name) == "" {
				return nil, fmt.Errorf("capability %q artifact: name is required", capName)
			}
			var mt string
			if rawMT, hasMT := m["media_type"]; hasMT && rawMT != nil {
				s, ok := rawMT.(string)
				if !ok {
					return nil, fmt.Errorf("capability %q artifact %q: media_type must be a string", capName, name)
				}
				mt = s
			}
			_, hasB64 := m["base64"]
			_, hasTxt := m["text"]
			if hasB64 == hasTxt {
				return nil, fmt.Errorf("capability %q artifact %q: give exactly one of base64 or text", capName, name)
			}
			var data []byte
			if hasB64 {
				b64, ok := m["base64"].(string)
				if !ok {
					return nil, fmt.Errorf("capability %q artifact %q: base64 must be a string", capName, name)
				}
				b, err := base64.StdEncoding.DecodeString(b64)
				if err != nil {
					return nil, fmt.Errorf("capability %q artifact %q: invalid base64: %w", capName, name, err)
				}
				data = b
			} else {
				txt, ok := m["text"].(string)
				if !ok {
					return nil, fmt.Errorf("capability %q artifact %q: text must be a string", capName, name)
				}
				data = []byte(txt)
			}
			res.Artifacts = append(res.Artifacts, actions.Artifact{Name: name, MediaType: mt, Data: data})
		}
	}

	if rawEv, present := envelope["evidence"]; present && rawEv != nil {
		switch ev := rawEv.(type) {
		case []any:
			for _, item := range ev {
				m, ok := item.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("capability %q: evidence list items must be {label, value} objects", capName)
				}
				label, ok := m["label"].(string)
				if !ok || strings.TrimSpace(label) == "" {
					return nil, fmt.Errorf("capability %q: evidence item requires a non-empty string label", capName)
				}
				if _, hasVal := m["value"]; !hasVal {
					return nil, fmt.Errorf("capability %q: evidence item %q requires a value", capName, label)
				}
				res.Evidence = append(res.Evidence, actions.EvidenceItem{
					Label: label,
					Value: formatEvidenceVal(m["value"]),
				})
			}
		case map[string]any:
			ks := make([]string, 0, len(ev))
			for k := range ev {
				ks = append(ks, k)
			}
			sort.Strings(ks)
			for _, k := range ks {
				res.Evidence = append(res.Evidence, actions.EvidenceItem{
					Label: k,
					Value: formatEvidenceVal(ev[k]),
				})
			}
		default:
			return nil, fmt.Errorf("capability %q: evidence must be an object or list of {label, value}", capName)
		}
	}

	if rawVal, present := envelope["gaps"]; present && rawVal != nil {
		rawGaps, ok := rawVal.([]any)
		if !ok {
			return nil, fmt.Errorf("capability %q: gaps must be a list of strings", capName)
		}
		for _, g := range rawGaps {
			s, ok := g.(string)
			if !ok {
				return nil, fmt.Errorf("capability %q: every entry in gaps must be a string", capName)
			}
			res.Gaps = append(res.Gaps, s)
		}
	}

	if rawVal, present := envelope["coverage"]; present && rawVal != nil {
		rawCov, ok := rawVal.([]any)
		if !ok {
			return nil, fmt.Errorf("capability %q: coverage must be a list of {surface, id} objects", capName)
		}
		for _, item := range rawCov {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("capability %q: each coverage entry must be a {surface, id} object", capName)
			}
			s, _ := m["surface"].(string)
			id, _ := m["id"].(string)
			if strings.TrimSpace(s) == "" || strings.TrimSpace(id) == "" {
				return nil, fmt.Errorf("capability %q: each coverage entry requires non-empty string surface and id", capName)
			}
			res.Coverage = append(res.Coverage, actions.CoveragePoint{Surface: s, ID: id})
		}
	}

	return res, nil
}

func formatEvidenceVal(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return match.Format(v)
}

func rejectMatchers(v any, where string) error {
	switch x := v.(type) {
	case *match.Matcher:
		return fmt.Errorf("%s: matcher %s can only be used in expect:, not in an action parameter", where, x.Desc)
	case map[string]any:
		for _, item := range x {
			if err := rejectMatchers(item, where); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range x {
			if err := rejectMatchers(item, where); err != nil {
				return err
			}
		}
	}
	return nil
}

func resolveLaunch(projectRoot string, cc *config.Capability, engine *expr.Engine, scope expr.Scope, faultEnv map[string]string, lenientEnv bool) ([]string, string, []string, string, error) {
	if len(cc.Command) == 0 {
		return nil, "", nil, "", errors.New("command is empty")
	}
	cmdArgs := make([]string, len(cc.Command))
	for i, c := range cc.Command {
		if engine != nil && scope != nil {
			v, err := engine.EvalString(c, scope)
			if err != nil {
				return nil, "", nil, "", fmt.Errorf("command: %w", err)
			}
			text, err := expr.Text(v)
			if err != nil {
				return nil, "", nil, "", fmt.Errorf("command: %w", err)
			}
			cmdArgs[i] = text
		} else {
			cmdArgs[i] = c
		}
	}
	if strings.Contains(cmdArgs[0], "/") && !filepath.IsAbs(cmdArgs[0]) {
		cmdArgs[0] = filepath.Join(projectRoot, cmdArgs[0])
	}

	var envSet []string
	names := make([]string, 0, len(cc.Env))
	for k := range cc.Env {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		val := cc.Env[k]
		if engine != nil && scope != nil {
			v, err := engine.EvalString(val, scope)
			if err != nil {
				if lenientEnv {
					continue
				}
				return nil, "", nil, "", fmt.Errorf("env.%s: %w", k, err)
			}
			text, err := expr.Text(v)
			if err != nil {
				if lenientEnv {
					continue
				}
				return nil, "", nil, "", fmt.Errorf("env.%s: %w", k, err)
			}
			val = text
		}
		envSet = append(envSet, k+"="+val)
	}
	if len(faultEnv) > 0 {
		fks := make([]string, 0, len(faultEnv))
		for k := range faultEnv {
			fks = append(fks, k)
		}
		sort.Strings(fks)
		for _, k := range fks {
			envSet = append(envSet, k+"="+faultEnv[k])
		}
	}

	dir := projectRoot
	var freshDir string
	switch cc.Workdir {
	case "":
	case "fresh":
		tmp, err := os.MkdirTemp("", "rapide-cap-")
		if err != nil {
			return nil, "", nil, "", err
		}
		freshDir = tmp
		dir = tmp
	default:
		dir = cc.Workdir
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(projectRoot, dir)
		}
	}

	fullEnv := sut.Environ(os.Environ(), cc.InheritEnv, envSet)
	return cmdArgs, dir, fullEnv, freshDir, nil
}

// hashCapabilitySource hashes every project-local file or package directory
// referenced in cmdArgs (resolving relative paths against launchDir first,
// then projectRoot, and excluding node_modules/ launchers unless fallback).
func hashCapabilitySource(projectRoot, launchDir string, cmdArgs []string) string {
	type target struct {
		rel  string
		path string
		dir  bool
	}
	var primary, fallback []target
	seen := map[string]bool{}
	for _, arg := range cmdArgs {
		if arg == "" || strings.HasPrefix(arg, "-") {
			continue
		}
		var p string
		var info os.FileInfo
		if filepath.IsAbs(arg) {
			if st, err := os.Stat(arg); err == nil {
				p, info = arg, st
			}
		} else {
			for _, base := range []string{launchDir, projectRoot} {
				if base == "" {
					continue
				}
				cand := filepath.Join(base, arg)
				if st, err := os.Stat(cand); err == nil {
					p, info = cand, st
					break
				}
			}
		}
		if info == nil {
			continue
		}
		rel, err := filepath.Rel(projectRoot, p)
		if err != nil || strings.HasPrefix(rel, "..") || rel == "." {
			continue
		}
		slashRel := filepath.ToSlash(rel)
		if seen[slashRel] {
			continue
		}
		seen[slashRel] = true
		t := target{rel: slashRel, path: p, dir: info.IsDir()}
		if strings.HasPrefix(slashRel, "node_modules/") {
			fallback = append(fallback, t)
		} else {
			primary = append(primary, t)
		}
	}
	targets := primary
	if len(targets) == 0 {
		targets = fallback
	}
	if len(targets) == 0 {
		return ""
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].rel < targets[j].rel })
	h := sha256.New()
	wrote := false
	for _, t := range targets {
		if !t.dir {
			hashFile(h, t.rel, t.path)
			wrote = true
			continue
		}
		var files []string
		_ = filepath.WalkDir(t.path, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				files = append(files, p)
			}
			if err != nil && d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		})
		sort.Strings(files)
		for _, f := range files {
			frel, _ := filepath.Rel(projectRoot, f)
			hashFile(h, filepath.ToSlash(frel), f)
			wrote = true
		}
	}
	if !wrote {
		return ""
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// hashFile adds a file to h. A file that cannot be read still changes the hash,
// so provenance never silently covers less than the whole capability.
func hashFile(h io.Writer, rel, path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(h, "%s:unreadable\n", rel)
		return
	}
	fmt.Fprintf(h, "%s:%d\n", rel, len(data))
	_, _ = h.Write(data)
}

// --- NDJSON JSON-RPC 2.0 subprocess transport ---

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return e.Message }

type stdoutMsg struct {
	line []byte
	err  error
}

type rpcProc struct {
	cmd        *exec.Cmd
	stdin      *os.File
	stdoutCh   chan stdoutMsg
	logFile    *os.File
	stderrDone chan struct{}
	done       chan struct{}
	closed     chan struct{}
	closeOnce  sync.Once

	callMu   sync.Mutex
	nextID   atomic.Int64
	stderrMu sync.Mutex
	stderr   []string
}

// startRPC launches a capability subprocess using explicit os.Pipe pairs so
// cmd.Wait never races with buffered stdout/stderr readers.
func startRPC(command []string, dir string, env []string, logPath string, onStderr func(string)) (*rpcProc, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		return nil, err
	}

	var logFile *os.File
	if logPath != "" {
		logFile, err = os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			inR.Close()
			inW.Close()
			outR.Close()
			outW.Close()
			errR.Close()
			errW.Close()
			return nil, err
		}
	}

	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = dir
	cmd.Env = env
	if cmd.Env == nil {
		cmd.Env = []string{}
	}
	cmd.Stdin = inR
	cmd.Stdout = outW
	cmd.Stderr = errW
	sut.SetProcessGroup(cmd)

	if err := cmd.Start(); err != nil {
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		errR.Close()
		errW.Close()
		if logFile != nil {
			logFile.Close()
		}
		return nil, err
	}
	// Close child ends in the parent so readers receive EOF when child exits.
	inR.Close()
	outW.Close()
	errW.Close()

	p := &rpcProc{
		cmd:        cmd,
		stdin:      inW,
		stdoutCh:   make(chan stdoutMsg, 16),
		logFile:    logFile,
		stderrDone: make(chan struct{}),
		done:       make(chan struct{}),
		closed:     make(chan struct{}),
	}

	// Single dedicated stdout reader goroutine prevents concurrent bufio.Reader access;
	// selects on p.closed so a noisy capability cannot block shutdown or leak outR.
	go func() {
		defer outR.Close()
		defer close(p.stdoutCh)
		br := bufio.NewReaderSize(outR, 64<<10)
		for {
			b, rerr := br.ReadBytes('\n')
			trimmed := bytes.TrimSpace(b)
			if len(trimmed) > 0 {
				cp := append([]byte(nil), trimmed...)
				select {
				case p.stdoutCh <- stdoutMsg{line: cp}:
				case <-p.closed:
					return
				}
			}
			if rerr != nil {
				if !errors.Is(rerr, io.EOF) {
					select {
					case p.stdoutCh <- stdoutMsg{err: rerr}:
					case <-p.closed:
					}
				}
				return
			}
		}
	}()

	// Dedicated stderr reader goroutine.
	go func() {
		defer close(p.stderrDone)
		defer errR.Close()
		sc := bufio.NewScanner(errR)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			p.stderrMu.Lock()
			p.stderr = append(p.stderr, line)
			if p.logFile != nil {
				fmt.Fprintln(p.logFile, line)
			}
			p.stderrMu.Unlock()
			if onStderr != nil {
				onStderr(line)
			}
		}
	}()

	go func() {
		_ = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *rpcProc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *rpcProc) stderrSummary() string {
	p.stderrMu.Lock()
	defer p.stderrMu.Unlock()
	n := len(p.stderr)
	if n == 0 {
		return ""
	}
	if n <= 16 {
		return strings.Join(p.stderr, "\n")
	}
	lines := make([]string, 0, 17)
	lines = append(lines, p.stderr[:6]...)
	lines = append(lines, fmt.Sprintf("... (%d lines omitted) ...", n-16))
	lines = append(lines, p.stderr[n-10:]...)
	return strings.Join(lines, "\n")
}

// hungUp returns the error for a capability that closed its pipes instead of
// answering. It is the same whether that happened before or after the request
// was written, and it first lets stderr, which usually says why, arrive.
func (p *rpcProc) hungUp(ctx context.Context, method string) error {
	select {
	case <-p.stderrDone:
	case <-ctx.Done():
	case <-time.After(500 * time.Millisecond): // a child process may hold stderr open
	}
	return fmt.Errorf("reading %s response: %w", method, io.EOF)
}

func (p *rpcProc) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	p.callMu.Lock()
	defer p.callMu.Unlock()

	id := p.nextID.Add(1)
	req := rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}
	line, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	line = append(line, '\n')

	// Perform stdin write asynchronously so cancellation interrupts blocked writes.
	writeErrCh := make(chan error, 1)
	go func() {
		_, werr := p.stdin.Write(line)
		writeErrCh <- werr
	}()

	select {
	case werr := <-writeErrCh:
		if errors.Is(werr, syscall.EPIPE) {
			return nil, p.hungUp(ctx, method)
		}
		if werr != nil {
			return nil, fmt.Errorf("writing %s request: %w", method, werr)
		}
	case <-ctx.Done():
		p.abort(2 * time.Second)
		return nil, ctx.Err()
	}

	select {
	case <-ctx.Done():
		p.abort(2 * time.Second)
		return nil, ctx.Err()
	case msg, ok := <-p.stdoutCh:
		if !ok {
			return nil, p.hungUp(ctx, method)
		}
		if msg.err != nil {
			return nil, fmt.Errorf("reading %s response: %w", method, msg.err)
		}
		var rawFields map[string]json.RawMessage
		if err := json.Unmarshal(msg.line, &rawFields); err != nil {
			return nil, fmt.Errorf("invalid JSON-RPC response on stdout (%q): %w", match.Truncate(string(msg.line), 160), err)
		}
		var resp rpcResponse
		if err := json.Unmarshal(msg.line, &resp); err != nil {
			return nil, fmt.Errorf("invalid JSON-RPC response on stdout (%q): %w", match.Truncate(string(msg.line), 160), err)
		}
		if resp.JSONRPC != "2.0" {
			return nil, fmt.Errorf("invalid JSON-RPC version %q (expected \"2.0\")", resp.JSONRPC)
		}
		if resp.ID != id {
			return nil, fmt.Errorf("JSON-RPC id mismatch: got %d, want %d", resp.ID, id)
		}
		_, hasResultKey := rawFields["result"]
		_, hasErrorKey := rawFields["error"]
		if hasResultKey == hasErrorKey {
			if hasResultKey {
				return nil, errors.New("invalid JSON-RPC response: must not include both result and error")
			}
			return nil, errors.New("invalid JSON-RPC response: must include either result or error")
		}
		if hasErrorKey {
			if resp.Error == nil {
				return nil, errors.New("invalid JSON-RPC response: error must be an object, not null")
			}
			return nil, resp.Error
		}
		return resp.Result, nil
	}
}

func (p *rpcProc) markClosed() {
	p.closeOnce.Do(func() { close(p.closed) })
}

// abort terminates the process group gracefully on cancellation/timeout.
func (p *rpcProc) abort(grace time.Duration) {
	p.markClosed()
	_ = p.stdin.Close()
	sut.SignalGroup(p.cmd, false)
	select {
	case <-p.done:
	case <-time.After(grace):
		sut.SignalGroup(p.cmd, true)
		<-p.done
	}
	sut.SignalGroup(p.cmd, true)
}

func (p *rpcProc) close(grace time.Duration) {
	p.markClosed()
	if !p.exited() {
		// Send best-effort shutdown line, then close stdin so both shutdown-aware
		// and stdin-EOF capabilities exit cleanly without hitting a kill timeout.
		id := p.nextID.Add(1)
		if b, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: "shutdown", Params: map[string]any{}}); err == nil {
			_, _ = p.stdin.Write(append(b, '\n'))
		}
		_ = p.stdin.Close()
		select {
		case <-p.done:
		case <-time.After(grace):
			sut.SignalGroup(p.cmd, false)
			select {
			case <-p.done:
			case <-time.After(grace):
				sut.SignalGroup(p.cmd, true)
				<-p.done
			}
		}
	} else {
		_ = p.stdin.Close()
	}

	// Unconditionally kill the entire process group after a brief SIGTERM grace
	// window so descendants ignoring SIGTERM or with redirected stdio cannot leak.
	sut.SignalGroup(p.cmd, false)
	select {
	case <-p.stderrDone:
	case <-time.After(min(grace, 500*time.Millisecond)):
	}
	sut.SignalGroup(p.cmd, true)
	select {
	case <-p.stderrDone:
	case <-time.After(1500 * time.Millisecond):
	}
	p.stderrMu.Lock()
	if p.logFile != nil {
		_ = p.logFile.Close()
		p.logFile = nil
	}
	p.stderrMu.Unlock()
}
