package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Carglass/rapide/internal/actions"
	"github.com/Carglass/rapide/internal/capability"
	"github.com/Carglass/rapide/internal/config"
	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/match"
	"github.com/Carglass/rapide/internal/proxy"
	"github.com/Carglass/rapide/internal/report"
	"github.com/Carglass/rapide/internal/steps"
	"github.com/Carglass/rapide/internal/sut"
)

// UpOptions configures `rapide up`.
type UpOptions struct {
	ConfigPath  string
	OutDir      string
	Seed        int64
	IdleTimeout time.Duration
	Replace     bool
	AsJSON      bool
	Version     string
	Stdout      io.Writer
}

// DoOptions configures `rapide do`.
type DoOptions struct {
	ConfigPath string
	OutDir     string
	Action     string
	KVArgs     []string
	ParamsJSON string
	ExpectRaw  string
	Within     string
	For        string
	Saves      []string
	AsJSON     bool
	Version    string
	Stdout     io.Writer
}

// StepOptions configures `rapide step`.
type StepOptions struct {
	ConfigPath   string
	OutDir       string
	Sentence     string
	DocString    string
	DocMediaType string
	AsJSON       bool
	Version      string
	Stdout       io.Writer
}

// RestartOptions configures `rapide restart`.
type RestartOptions struct {
	ConfigPath string
	OutDir     string
	Name       string
	All        bool
	AsJSON     bool
	Stdout     io.Writer
}

// ResetOptions configures `rapide reset`.
type ResetOptions struct {
	ConfigPath string
	OutDir     string
	AsJSON     bool
	Stdout     io.Writer
}

// LogsOptions configures `rapide logs`.
type LogsOptions struct {
	ConfigPath string
	OutDir     string
	Name       string
	Tail       int
	All        bool
	AsJSON     bool
	Stdout     io.Writer
}

// DownOptions configures `rapide down`.
type DownOptions struct {
	ConfigPath string
	OutDir     string
	Stdout     io.Writer
}

// Up starts a detached live session daemon and waits until every participant,
// proxy, and capability is ready.
func Up(ctx context.Context, o UpOptions) int {
	cwd, _ := os.Getwd()
	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout)
	if code != ExitPassed {
		return code
	}

	if existing, status, ok := activeSession(ctx, t.outBase); ok {
		if !o.Replace {
			return renderAlreadyRunning(o.AsJSON, t.out, existing, status)
		}
		_ = shutdownSession(ctx, existing, t.outBase)
	}

	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  could not locate rapide binary: %v\n", err)
		return ExitSUT
	}
	if err := os.MkdirAll(t.outBase, 0o755); err != nil {
		fmt.Fprintf(o.Stdout, "CONFIG ERROR\n  %v\n", err)
		return ExitConfig
	}
	ensureOutGitignore(t.outBase)
	readyFile := filepath.Join(t.outBase, fmt.Sprintf(".ready-%d-%s.json", os.Getpid(), randomToken()[:8]))
	defer func() { _ = os.Remove(readyFile) }()

	idle := o.IdleTimeout
	if idle == 0 {
		idle = 30 * time.Minute
	}
	serveArgs := []string{
		"_serve",
		"--config", t.cfgPath,
		"--out", t.outBase,
		"--seed", strconv.FormatInt(o.Seed, 10),
		"--idle-timeout", idle.String(),
		"--ready-file", readyFile,
	}
	logPath := filepath.Join(t.outBase, "session-daemon.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		fmt.Fprintf(o.Stdout, "CONFIG ERROR\n  %v\n", err)
		return ExitConfig
	}
	cmd := exec.CommandContext(context.WithoutCancel(ctx), exe, serveArgs...)
	cmd.Dir = t.cfg.ProjectRoot
	cmd.Env = os.Environ()
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	sut.SetDetached(cmd)
	if err := cmd.Start(); err != nil {
		logFile.Close()
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  could not start session daemon: %v\n", err)
		return ExitSUT
	}
	logFile.Close()

	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()

	ready, waitCode := waitForReadyFile(ctx, readyFile, cmd, exited)
	if waitCode != ExitPassed {
		if ready != nil && ready.Error != nil {
			t.out.RunError(ready.Error, "")
			return waitCode
		}
		if waitCode == ExitInterrupted {
			return ExitInterrupted
		}
		tail := readFileTail(logPath, 20)
		fmt.Fprintf(o.Stdout, "SESSION FAILED\n  daemon exited before becoming ready\n")
		for _, line := range tail {
			fmt.Fprintf(o.Stdout, "  %s\n", line)
		}
		return waitCode
	}
	if ready.Error != nil {
		t.out.RunError(ready.Error, "")
		return ready.ExitCode
	}
	if o.AsJSON {
		return encodeJSONOut(o.Stdout, ready)
	}
	renderUpReady(t.out, o.Version, t.cfgPath, ready)
	return ExitPassed
}

func waitForReadyFile(ctx context.Context, readyFile string, cmd *exec.Cmd, exited <-chan struct{}) (*ReadyReport, int) {
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()
	for {
		if data, err := os.ReadFile(readyFile); err == nil {
			var r ReadyReport
			if err := json.Unmarshal(data, &r); err == nil {
				if r.Ready {
					return &r, ExitPassed
				}
				code := r.ExitCode
				if code == 0 {
					code = ExitSUT
				}
				return &r, code
			}
		}
		select {
		case <-ctx.Done():
			sut.SignalGroup(cmd, false)
			return nil, ExitInterrupted
		case <-exited:
			if data, err := os.ReadFile(readyFile); err == nil {
				var r ReadyReport
				if err := json.Unmarshal(data, &r); err == nil {
					code := r.ExitCode
					if code == 0 {
						code = ExitSUT
					}
					return &r, code
				}
			}
			return nil, ExitSUT
		case <-ticker.C:
		}
	}
}

func renderAlreadyRunning(asJSON bool, out *report.Printer, st *SessionState, status *SessionStatus) int {
	if asJSON {
		return encodeJSONOut(out.W, status)
	}
	fmt.Fprintf(out.W, "READY  live session %s already running (pid %d, seed %d)\n", st.SessionID, st.PID, st.Seed)
	for _, p := range status.Participants {
		if p.URL != "" {
			fmt.Fprintf(out.W, "  %-9s %s\n", p.Name, p.URL)
		}
	}
	for _, prx := range status.Proxies {
		fmt.Fprintf(out.W, "  proxy     %s → %s\n", prx.Name, prx.URL)
	}
	fmt.Fprintf(out.W, "  timeline  %s\n", out.Abs(st.Timeline))
	return ExitPassed
}

func renderUpReady(out *report.Printer, version, cfgPath string, r *ReadyReport) {
	fmt.Fprintf(out.W, "rapide %s · %s · live session %s · seed %d\n", version, out.Abs(cfgPath), r.State.SessionID, r.State.Seed)
	for _, p := range r.Participants {
		out.ParticipantReady(p)
	}
	for _, prx := range r.Proxies {
		fmt.Fprintf(out.W, "%-9s %s → %s (target %s)\n", "proxy", prx.Name, prx.URL, prx.Target)
	}
	for _, c := range r.Capabilities {
		fmt.Fprintf(out.W, "%-9s %s (%s): %s\n", "cap", c.Name, c.Lifecycle, strings.Join(c.Actions, ", "))
	}
	fmt.Fprintf(out.W, "\nREADY  live session active\n")
	fmt.Fprintf(out.W, "  timeline  %s\n", out.Abs(r.State.Timeline))
	fmt.Fprintf(out.W, "  next      rapide do <action> [key=value...] [--expect JSON]\n")
	fmt.Fprintf(out.W, "            rapide step '<sentence>'\n")
	fmt.Fprintf(out.W, "            rapide restart | rapide logs | rapide promote | rapide down\n")
}

// Down stops the active live session and tears down its entire process tree.
func Down(ctx context.Context, o DownOptions) int {
	cwd, _ := os.Getwd()
	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout)
	if code != ExitPassed {
		return code
	}
	st, _, ok := activeSession(ctx, t.outBase)
	if !ok {
		fmt.Fprintf(o.Stdout, "no live session is running\n")
		return ExitPassed
	}
	if err := shutdownSession(ctx, st, t.outBase); err != nil {
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  %v\n", err)
		return ExitFailed
	}
	fmt.Fprintf(o.Stdout, "STOPPED  live session %s\n", st.SessionID)
	return ExitPassed
}

// Do runs a single action (core, bundled, or capability) against the live
// session — or directly in-process when the config declares no participants or
// proxies.
func Do(ctx context.Context, o DoOptions) int {
	cwd, _ := os.Getwd()
	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout)
	if code != ExitPassed {
		return code
	}
	st, status, ok := activeSession(ctx, t.outBase)
	if !ok {
		if len(t.cfg.Participants) == 0 && len(t.cfg.Proxies) == 0 {
			return doOneShot(ctx, t.cfg, o, t.out)
		}
		names := make([]string, len(t.cfg.Participants))
		for i, p := range t.cfg.Participants {
			names[i] = p.Name
		}
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  no live session is running (project declares participants: %s)\n  start one with: rapide up\n", strings.Join(names, ", "))
		return ExitConfig
	}

	var spec *actions.Spec
	for _, sp := range status.ActionSpecs {
		if sp.Name == o.Action {
			spec = sp
			break
		}
	}
	params, err := buildDoParams(spec, o)
	if err != nil {
		fmt.Fprintf(o.Stdout, "CONFIG ERROR\n  %v\n", err)
		return ExitConfig
	}
	rawParams, err := json.Marshal(params)
	if err != nil {
		fmt.Fprintf(o.Stdout, "CONFIG ERROR\n  %v\n", err)
		return ExitConfig
	}
	var res ExecResult
	if err := sessionPost(ctx, st, "/do", DoRequest{Action: o.Action, RawParams: rawParams}, &res); err != nil {
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  %v\n", err)
		return ExitSUT
	}
	return renderExecResult(t.out, o.AsJSON, &res)
}

func doOneShot(ctx context.Context, cfg *config.Config, o DoOptions, out *report.Printer) int {
	engine, err := expr.New()
	if err != nil {
		fmt.Fprintf(o.Stdout, "CONFIG ERROR\n  %v\n", err)
		return ExitConfig
	}
	reg := actions.NewRegistry()
	proxy.RegisterAction(reg, map[string]*proxy.Instance{})
	previewBase, varErr := PreviewBaseScope(cfg, engine)
	if varErr != nil {
		fmt.Fprintf(o.Stdout, "CONFIG ERROR\n  %v\n", varErr)
		return ExitConfig
	}
	caps, capErrs := capability.Load(ctx, cfg, reg, engine, previewBase)
	if len(capErrs) > 0 {
		out.RunError(makeConfigRunError(capErrs), "")
		return ExitConfig
	}
	defer caps.Close()

	spec, _ := reg.Lookup(o.Action)
	params, err := buildDoParams(spec, o)
	if err != nil {
		fmt.Fprintf(o.Stdout, "CONFIG ERROR\n  %v\n", err)
		return ExitConfig
	}
	act := &config.Action{Name: o.Action, Params: params, Source: "cli"}
	if err := reg.ValidateAction(act); err != nil {
		fmt.Fprintf(o.Stdout, "CONFIG ERROR\n  %v\n", err)
		return ExitConfig
	}

	outBase := o.OutDir
	if outBase == "" {
		outBase = filepath.Join(cfg.Dir, "out")
	}
	outBase, _ = filepath.Abs(outBase)
	runID := newRunID()
	runDir := filepath.Join(outBase, "oneshot-"+runID)
	_ = os.MkdirAll(runDir, 0o755)
	ensureOutGitignore(outBase)

	r := &run{
		cfg:     cfg,
		rep:     &report.Report{Version: o.Version, RunID: runID, Seed: 1, StartedAt: time.Now(), Config: cfg.Path},
		runDir:  runDir,
		out:     out,
		engine:  engine,
		reg:     reg,
		caps:    caps,
		proxies: map[string]*proxy.Instance{},
		covSeen: map[string]bool{},
		gapSeen: map[string]bool{},
	}
	_ = r.initBaseScope()
	if err := caps.PrepareRun(runDir, r.base, nil, nil); err != nil {
		fmt.Fprintf(o.Stdout, "CAPABILITY ERROR\n  %v\n", err)
		return ExitSUT
	}
	tlPath := filepath.Join(runDir, "timeline.jsonl")
	tl := newTimeline(tlPath, time.Now())
	defer tl.close()
	ls := &liveSession{
		r:         r,
		state:     &SessionState{SessionID: runID, SessionDir: runDir, Timeline: tlPath},
		startedAt: time.Now(),
		partLogs:  map[string][]string{},
	}
	ls.sc = ls.newScenarioState(tl)
	_ = caps.BeforeScenario(ctx, ls.sc.info)
	res := ls.execAction(ctx, DoRequest{Action: o.Action, Params: params})
	return renderExecResult(out, o.AsJSON, &res)
}

// Step runs one Gherkin step sentence in the active live session.
func Step(ctx context.Context, o StepOptions) int {
	cwd, _ := os.Getwd()
	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout)
	if code != ExitPassed {
		return code
	}
	st, _, ok := activeSession(ctx, t.outBase)
	if !ok {
		if len(t.cfg.Participants) == 0 && len(t.cfg.Proxies) == 0 {
			return stepOneShot(ctx, t.cfg, o, t.out)
		}
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  no live session is running\n  start one with: rapide up\n")
		return ExitConfig
	}
	var res ExecResult
	err := sessionPost(ctx, st, "/step", StepRequest{
		Sentence:     o.Sentence,
		DocString:    o.DocString,
		DocMediaType: o.DocMediaType,
	}, &res)
	if err != nil {
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  %v\n", err)
		return ExitSUT
	}
	return renderExecResult(t.out, o.AsJSON, &res)
}

func stepOneShot(ctx context.Context, cfg *config.Config, o StepOptions, out *report.Printer) int {
	engine, err := expr.New()
	if err != nil {
		fmt.Fprintf(o.Stdout, "CONFIG ERROR\n  %v\n", err)
		return ExitConfig
	}
	reg := actions.NewRegistry()
	proxy.RegisterAction(reg, map[string]*proxy.Instance{})
	previewBase, varErr := PreviewBaseScope(cfg, engine)
	if varErr != nil {
		fmt.Fprintf(o.Stdout, "CONFIG ERROR\n  %v\n", varErr)
		return ExitConfig
	}
	caps, capErrs := capability.Load(ctx, cfg, reg, engine, previewBase)
	if len(capErrs) > 0 {
		out.RunError(makeConfigRunError(capErrs), "")
		return ExitConfig
	}
	defer caps.Close()
	stepReg, stepErr := steps.New(cfg)
	if stepErr != nil {
		out.RunError(makeConfigRunError(stepErr), "")
		return ExitConfig
	}

	outBase := o.OutDir
	if outBase == "" {
		outBase = filepath.Join(cfg.Dir, "out")
	}
	outBase, _ = filepath.Abs(outBase)
	runID := newRunID()
	runDir := filepath.Join(outBase, "oneshot-"+runID)
	_ = os.MkdirAll(runDir, 0o755)
	ensureOutGitignore(outBase)

	r := &run{
		cfg:     cfg,
		rep:     &report.Report{Version: o.Version, RunID: runID, Seed: 1, StartedAt: time.Now(), Config: cfg.Path},
		runDir:  runDir,
		out:     out,
		engine:  engine,
		reg:     reg,
		caps:    caps,
		proxies: map[string]*proxy.Instance{},
		covSeen: map[string]bool{},
		gapSeen: map[string]bool{},
	}
	_ = r.initBaseScope()
	_ = caps.PrepareRun(runDir, r.base, nil, nil)
	tlPath := filepath.Join(runDir, "timeline.jsonl")
	tl := newTimeline(tlPath, time.Now())
	defer tl.close()
	ls := &liveSession{
		r:         r,
		stepReg:   stepReg,
		state:     &SessionState{SessionID: runID, SessionDir: runDir, Timeline: tlPath},
		startedAt: time.Now(),
		partLogs:  map[string][]string{},
	}
	ls.sc = ls.newScenarioState(tl)
	_ = caps.BeforeScenario(ctx, ls.sc.info)
	res := ls.execStep(ctx, StepRequest{Sentence: o.Sentence, DocString: o.DocString, DocMediaType: o.DocMediaType})
	return renderExecResult(out, o.AsJSON, &res)
}

// Restart restarts the SUT (or a named participant, or --all) in the active live session.
func Restart(ctx context.Context, o RestartOptions) int {
	cwd, _ := os.Getwd()
	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout)
	if code != ExitPassed {
		return code
	}
	st, _, ok := activeSession(ctx, t.outBase)
	if !ok {
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  no live session is running\n  start one with: rapide up\n")
		return ExitConfig
	}
	var res RestartResult
	if err := sessionPost(ctx, st, "/restart", RestartRequest{Name: o.Name, All: o.All}, &res); err != nil {
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  %v\n", err)
		return ExitSUT
	}
	if o.AsJSON {
		_ = encodeJSONOut(o.Stdout, res)
		return res.ExitCode
	}
	if res.Error != nil {
		t.out.RunError(res.Error, st.SessionDir)
		return res.ExitCode
	}
	for _, p := range res.Restarted {
		t.out.ParticipantReady(p)
	}
	fmt.Fprintf(o.Stdout, "RESTARTED  %d participant%s in %s\n", len(res.Restarted), plural(len(res.Restarted)), report.Duration(res.DurationMS))
	return res.ExitCode
}

// Reset clears session variables, proxy calls, history, and resets capabilities
// without restarting the SUT.
func Reset(ctx context.Context, o ResetOptions) int {
	cwd, _ := os.Getwd()
	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout)
	if code != ExitPassed {
		return code
	}
	st, _, ok := activeSession(ctx, t.outBase)
	if !ok {
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  no live session is running\n  start one with: rapide up\n")
		return ExitConfig
	}
	var res ResetResult
	if err := sessionPost(ctx, st, "/reset", map[string]any{}, &res); err != nil {
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  %v\n", err)
		return ExitSUT
	}
	if o.AsJSON {
		_ = encodeJSONOut(o.Stdout, res)
		return res.ExitCode
	}
	if res.Error != "" {
		fmt.Fprintf(o.Stdout, "RESET FAILED  %s\n", res.Error)
		return res.ExitCode
	}
	fmt.Fprintf(o.Stdout, "RESET  vars, proxies, capabilities, and history cleared (uid %s)\n", res.UID)
	return ExitPassed
}

// Logs prints captured output lines from the live session's participants or capabilities.
func Logs(ctx context.Context, o LogsOptions) int {
	cwd, _ := os.Getwd()
	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout)
	if code != ExitPassed {
		return code
	}
	st, _, ok := activeSession(ctx, t.outBase)
	if !ok {
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  no live session is running\n  start one with: rapide up\n")
		return ExitConfig
	}
	q := fmt.Sprintf("/logs?name=%s&tail=%d&all=%t", url.QueryEscape(o.Name), o.Tail, o.All)
	var res LogsResult
	if err := sessionGet(ctx, st, q, &res); err != nil {
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  %v\n", err)
		return ExitSUT
	}
	if o.AsJSON {
		return encodeJSONOut(o.Stdout, res)
	}
	for i, src := range res.Sources {
		if i > 0 {
			fmt.Fprintln(o.Stdout)
		}
		fmt.Fprintf(o.Stdout, "=== %s (%s) ===\n", src.Name, t.out.Abs(src.Path))
		if len(src.Lines) == 0 {
			fmt.Fprintf(o.Stdout, "(no output)\n")
			continue
		}
		for _, line := range src.Lines {
			fmt.Fprintln(o.Stdout, line)
		}
	}
	return ExitPassed
}

type sessionTarget struct {
	cfgPath string
	cfg     *config.Config
	outBase string
	out     *report.Printer
}

func resolveSessionTarget(cfgFlag, outFlag, cwd string, stdout io.Writer) (sessionTarget, int) {
	out := &report.Printer{W: stdout, Cwd: cwd, ProjectRoot: cwd}
	cfgPath := cfgFlag
	if cfgPath == "" {
		found, err := config.Find(cwd)
		if err != nil {
			fmt.Fprintf(stdout, "CONFIG ERROR\n  %v\n", err)
			return sessionTarget{out: out}, ExitConfig
		}
		cfgPath = found
	}
	cfgAbs, _ := filepath.Abs(cfgPath)
	cfg, err := config.Load(cfgAbs)
	if cfg == nil {
		out.RunError(makeConfigRunError(err), "")
		return sessionTarget{out: out}, ExitConfig
	}
	out.ProjectRoot = cfg.ProjectRoot
	for _, p := range cfg.Participants {
		if p.Role == "sut" {
			out.HasSUT = true
			break
		}
	}
	outBase := outFlag
	if outBase == "" {
		outBase = filepath.Join(cfg.Dir, "out")
	}
	outBase, _ = filepath.Abs(outBase)
	return sessionTarget{cfgPath: cfgAbs, cfg: cfg, outBase: outBase, out: out}, ExitPassed
}

func activeSession(ctx context.Context, outBase string) (*SessionState, *SessionStatus, bool) {
	st, err := readSessionState(outBase)
	if err != nil {
		return nil, nil, false
	}
	if !sut.ProcessAlive(st.PID) {
		_ = os.Remove(filepath.Join(outBase, sessionStateFile))
		return nil, nil, false
	}
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var status SessionStatus
	if err := sessionGet(qctx, st, "/status", &status); err != nil {
		_ = os.Remove(filepath.Join(outBase, sessionStateFile))
		return nil, nil, false
	}
	return st, &status, true
}

func shutdownSession(ctx context.Context, st *SessionState, outBase string) error {
	var ack map[string]any
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_ = sessionPost(sctx, st, "/shutdown", map[string]any{}, &ack)
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if !sut.ProcessAlive(st.PID) {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	_ = os.Remove(filepath.Join(outBase, sessionStateFile))
	return nil
}

func sessionGet(ctx context.Context, st *SessionState, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, st.URL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+st.Token)
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("session %s returned %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func sessionPost(ctx context.Context, st *SessionState, path string, payload, out any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, st.URL+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+st.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("session %s returned %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func buildDoParams(spec *actions.Spec, o DoOptions) (map[string]any, error) {
	params := map[string]any{}
	if o.ParamsJSON != "" {
		v, err := actions.DecodeJSON([]byte(o.ParamsJSON))
		if err != nil {
			return nil, fmt.Errorf("--params: invalid JSON: %w", err)
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil, errors.New("--params must be a JSON object")
		}
		maps.Copy(params, m)
	}
	paramTypes := map[string]string{}
	if spec != nil {
		for _, p := range spec.Params {
			paramTypes[p.Name] = p.Type
		}
	}
	for _, kv := range o.KVArgs {
		k, raw, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("parameter %q must be key=value (or pass --params '{...}')", kv)
		}
		v, err := parseCLIParamValue(k, raw, paramTypes[k])
		if err != nil {
			return nil, err
		}
		params[k] = v
	}
	if err := applyDoModifiers(params, o); err != nil {
		return nil, err
	}
	return params, nil
}

func applyDoModifiers(params map[string]any, o DoOptions) error {
	if o.ExpectRaw != "" {
		v, err := parseAnyCLIValue(o.ExpectRaw)
		if err != nil {
			return fmt.Errorf("--expect: %w", err)
		}
		params["expect"] = v
	}
	if o.Within != "" {
		params["within"] = o.Within
	}
	if o.For != "" {
		params["for"] = o.For
	}
	if len(o.Saves) == 0 {
		return nil
	}
	saveMap := map[string]any{}
	if existing, ok := params["save"].(map[string]any); ok {
		maps.Copy(saveMap, existing)
	}
	for _, s := range o.Saves {
		target, val, ok := strings.Cut(s, "=")
		if !ok || target == "" {
			return fmt.Errorf("--save %q must be target=expression", s)
		}
		saveMap[target] = val
	}
	params["save"] = saveMap
	return nil
}

func parseCLIParamValue(name, raw, typ string) (any, error) {
	trimmed := strings.TrimSpace(raw)
	if typ == "object" || typ == "array" {
		if strings.HasPrefix(trimmed, "{{") && strings.HasSuffix(trimmed, "}}") {
			return raw, nil
		}
		v, err := actions.DecodeJSON([]byte(trimmed))
		if err != nil {
			return nil, fmt.Errorf("%s: invalid JSON: %w", name, err)
		}
		return v, nil
	}
	if typ == "" || typ == "any" {
		return parseAnyCLIValue(raw)
	}
	if expr.HasTemplate(raw) {
		return raw, nil
	}
	switch typ {
	case "string", "duration":
		return raw, nil
	case "int":
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s: expected integer, got %q", name, raw)
		}
		return n, nil
	case "number":
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return n, nil
		}
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return nil, fmt.Errorf("%s: expected number, got %q", name, raw)
		}
		return f, nil
	case "bool":
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: expected boolean (true/false), got %q", name, raw)
		}
		return b, nil
	default:
		return parseAnyCLIValue(raw)
	}
}

func parseAnyCLIValue(raw string) (any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return raw, nil
	}
	if !strings.HasPrefix(trimmed, "{{") && (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) {
		return actions.DecodeJSON([]byte(trimmed))
	}
	if expr.HasTemplate(raw) {
		return raw, nil
	}
	if trimmed == "true" || trimmed == "false" || trimmed == "null" || (strings.HasPrefix(trimmed, `"`) && strings.HasSuffix(trimmed, `"`)) {
		if v, err := actions.DecodeJSON([]byte(trimmed)); err == nil {
			return v, nil
		}
	}
	if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return n, nil
	}
	if f, err := strconv.ParseFloat(trimmed, 64); err == nil {
		return f, nil
	}
	return raw, nil
}

func renderExecResult(out *report.Printer, asJSON bool, res *ExecResult) int {
	if asJSON {
		_ = encodeJSONOut(out.W, res)
		return res.ExitCode
	}
	if res.RunError != nil {
		out.RunError(res.RunError, "")
		return res.ExitCode
	}
	label := res.Action
	if label == "" {
		label = res.Sentence
	}
	row := func(k, text string) {
		lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
		fmt.Fprintf(out.W, "  %-9s %s\n", k, lines[0])
		for _, l := range lines[1:] {
			fmt.Fprintf(out.W, "  %-9s %s\n", "", l)
		}
	}

	switch res.Status {
	case "verified":
		fmt.Fprintf(out.W, "VERIFIED  %s (%s)\n", label, report.Duration(res.DurationMS))
		if res.Definition != "" {
			row("defined", fmt.Sprintf("%s  %s", out.Path(res.Definition), res.Pattern))
		}
		row("checks", fmt.Sprintf("%d expectation%s passed", res.Assertions, plural(res.Assertions)))
		renderObsAndMeta(out, row, res)
	case "observed":
		fmt.Fprintf(out.W, "OBSERVED  %s (%s)\n", label, report.Duration(res.DurationMS))
		if res.Definition != "" {
			row("defined", fmt.Sprintf("%s  %s", out.Path(res.Definition), res.Pattern))
		}
		renderObsAndMeta(out, row, res)
	case "ok":
		fmt.Fprintf(out.W, "OK  %s (%s)\n", label, report.Duration(res.DurationMS))
		if res.Definition != "" {
			row("defined", fmt.Sprintf("%s  %s", out.Path(res.Definition), res.Pattern))
		}
		renderObsAndMeta(out, row, res)
	case "sut_exited":
		fmt.Fprintf(out.W, "SUT EXITED  %s\n", res.Error.Message)
		if len(res.SUTLog) > 0 {
			row("sut log", strings.Join(res.SUTLog, "\n"))
		}
	default:
		fmt.Fprintf(out.W, "FAIL  %s (%s)\n", label, report.Duration(res.DurationMS))
		if res.Definition != "" {
			row("defined", fmt.Sprintf("%s  %s", out.Path(res.Definition), res.Pattern))
		}
		if res.Error != nil {
			if res.Error.Action != "" && res.Error.Action != label {
				row("action", fmt.Sprintf("%s  (%s)", res.Error.Action, out.Path(res.Error.ActionSource)))
			}
			msg := res.Error.Message
			if len(res.Error.Mismatches) > 0 {
				msg += "\n" + match.Summary(res.Error.Mismatches)
			}
			row(res.Error.Kind, msg)
			for _, item := range res.Error.Evidence {
				row(item.Label, item.Value)
			}
		}
		renderMeta(out, row, res, true)
	}
	return res.ExitCode
}

func renderObsAndMeta(out *report.Printer, row func(string, string), res *ExecResult) {
	if res.Obs != nil {
		if data, err := json.MarshalIndent(redactObsForDisplay(res.Obs), "", "  "); err == nil {
			row("observed", match.Truncate(string(data), 4000))
		}
	}
	for _, item := range res.Evidence {
		row(item.Label, item.Value)
	}
	if len(res.Saved) > 0 {
		keys := make([]string, 0, len(res.Saved))
		for k := range res.Saved {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s = %s", k, match.Format(res.Saved[k])))
		}
		row("saved", strings.Join(parts, "\n"))
	}
	renderMeta(out, row, res, false)
}

func renderMeta(out *report.Printer, row func(string, string), res *ExecResult, showEmptySUTLog bool) {
	if len(res.Artifacts) > 0 {
		paths := make([]string, len(res.Artifacts))
		for i, a := range res.Artifacts {
			paths[i] = out.Abs(a)
		}
		row("artifacts", strings.Join(paths, "\n"))
	}
	if len(res.Gaps) > 0 {
		row("gaps", strings.Join(res.Gaps, "\n"))
	}
	if len(res.ProxyCalls) > 0 {
		lines := make([]string, 0, len(res.ProxyCalls))
		for _, c := range res.ProxyCalls {
			lines = append(lines, fmt.Sprintf("%s: %s %s → %d (%dms)", c.Proxy, c.Method, c.Path, c.Status, c.DurationMS))
		}
		row("proxy", strings.Join(lines, "\n"))
	}
	if len(res.SUTLog) > 0 {
		tail := res.SUTLog
		if len(tail) > 10 {
			tail = tail[len(tail)-10:]
		}
		row("sut log", strings.Join(tail, "\n"))
	} else if showEmptySUTLog && out.HasSUT {
		row("sut log", "(no output while this action ran)")
	}
	if res.Timeline != "" {
		row("timeline", out.Abs(res.Timeline))
	}
}

func readFileTail(path string, n int) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

func encodeJSONOut(w io.Writer, v any) int {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		fmt.Fprintln(w, err)
		return ExitConfig
	}
	return ExitPassed
}

func redactObsForDisplay(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	out := make(map[string]any, len(m))
	for k, val := range m {
		if k == "headers" || k == "request_headers" || k == "response_headers" {
			if hm, isMap := val.(map[string]any); isMap {
				red := make(map[string]any, len(hm))
				for hk, hv := range hm {
					if isSensitiveHeaderName(hk) {
						if s, isStr := hv.(string); isStr {
							red[hk] = actions.Redact(s)
							continue
						}
					}
					red[hk] = hv
				}
				out[k] = red
				continue
			}
		}
		out[k] = val
	}
	return out
}

func isSensitiveHeaderName(name string) bool {
	switch strings.ToLower(name) {
	case "authorization", "proxy-authorization", "cookie", "set-cookie", "x-api-key", "api-key":
		return true
	default:
		return false
	}
}
