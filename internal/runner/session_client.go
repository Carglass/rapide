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

	"go.yaml.in/yaml/v3"

	"github.com/Carglass/rapide/internal/actions"
	"github.com/Carglass/rapide/internal/config"
	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/match"
	"github.com/Carglass/rapide/internal/report"
	"github.com/Carglass/rapide/internal/sut"
)

// UpOptions configures `rapide up`.
type UpOptions struct {
	ConfigPath  string
	OutDir      string
	Seed        int64
	IdleTimeout time.Duration // 0 disables idle expiry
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
	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout, o.AsJSON, false)
	if code != ExitPassed {
		return code
	}
	if err := os.MkdirAll(t.outBase, 0o755); err != nil {
		return emitClientError(o.Stdout, o.AsJSON, "CONFIG ERROR", err.Error(), ExitConfig)
	}
	ensureOutGitignore(t.outBase)

	unlock, lockErr := acquireUpLock(ctx, t.outBase)
	if lockErr != nil {
		if ctx.Err() != nil {
			return ExitInterrupted
		}
		return emitClientError(o.Stdout, o.AsJSON, "SESSION ERROR", lockErr.Error(), ExitSUT)
	}
	defer unlock()

	probe := probeSession(ctx, t.outBase, t.cfgPath)
	if probe.err != nil {
		return emitClientError(o.Stdout, o.AsJSON, "SESSION ERROR", probe.err.Error(), probe.exitCode)
	}
	if probe.active {
		if !o.Replace {
			return renderAlreadyRunning(o.AsJSON, t.out, t.cfg, probe.state, probe.status, o.Seed)
		}
		if err := shutdownSession(ctx, probe.state, t.outBase); err != nil {
			return emitClientError(o.Stdout, o.AsJSON, "SESSION ERROR", err.Error(), ExitSUT)
		}
	}

	exe, err := os.Executable()
	if err != nil {
		return emitClientError(o.Stdout, o.AsJSON, "SESSION ERROR", "could not locate rapide binary: "+err.Error(), ExitSUT)
	}
	readyFile := filepath.Join(t.outBase, fmt.Sprintf(".ready-%d-%s.json", os.Getpid(), randomToken()[:8]))
	defer func() { _ = os.Remove(readyFile) }()

	serveArgs := []string{
		"_serve",
		"--config", t.cfgPath,
		"--out", t.outBase,
		"--seed", strconv.FormatInt(o.Seed, 10),
		"--idle-timeout", o.IdleTimeout.String(),
		"--ready-file", readyFile,
	}
	logPath := filepath.Join(t.outBase, "session-daemon.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return emitClientError(o.Stdout, o.AsJSON, "CONFIG ERROR", err.Error(), ExitConfig)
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
		return emitClientError(o.Stdout, o.AsJSON, "SESSION ERROR", "could not start session daemon: "+err.Error(), ExitSUT)
	}
	logFile.Close()

	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()

	ready, waitCode := waitForReadyFile(ctx, readyFile, cmd, exited, o.Stdout)
	if waitCode != ExitPassed {
		if waitCode == ExitInterrupted {
			return ExitInterrupted
		}
		if ready != nil && ready.Error != nil {
			if o.AsJSON {
				_ = encodeJSONOut(o.Stdout, ready)
				return waitCode
			}
			t.out.RunError(ready.Error, "")
			return waitCode
		}
		tail := readFileTail(logPath, 20)
		msg := "daemon exited before becoming ready"
		if len(tail) > 0 {
			msg += "\n" + strings.Join(tail, "\n")
		}
		return emitClientError(o.Stdout, o.AsJSON, "SESSION FAILED", msg, waitCode)
	}
	if ready.Error != nil {
		if o.AsJSON {
			_ = encodeJSONOut(o.Stdout, ready)
			return ready.ExitCode
		}
		t.out.RunError(ready.Error, "")
		return ready.ExitCode
	}
	if o.AsJSON {
		return encodeJSONOut(o.Stdout, ready)
	}
	renderUpReady(t.out, o.Version, t.cfgPath, ready)
	return ExitPassed
}

func acquireUpLock(ctx context.Context, outBase string) (func(), error) {
	lockPath := filepath.Join(outBase, ".up.lock")
	deadline := time.Now().Add(30 * time.Second)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
			f.Close()
			return func() { _ = os.Remove(lockPath) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		// Recover from a crashed holder if its PID is no longer alive.
		if data, rerr := os.ReadFile(lockPath); rerr == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(data))); perr == nil && pid > 0 && !sut.ProcessAlive(pid) {
				_ = os.Remove(lockPath)
				continue
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for another `rapide up` (lock: %s)", lockPath)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func waitForReadyFile(ctx context.Context, readyFile string, cmd *exec.Cmd, exited <-chan struct{}, w io.Writer) (*ReadyReport, int) {
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()
	for {
		if r, code, ok := readReadyReport(readyFile); ok {
			return r, code
		}
		select {
		case <-ctx.Done():
			if killed := stopChildProcess(cmd, exited); killed && w != nil {
				fmt.Fprintf(w, "INTERRUPTED  session daemon did not stop within grace period and was force-killed; verify no participant processes remain\n")
			}
			return nil, ExitInterrupted
		case <-exited:
			if r, code, ok := readReadyReport(readyFile); ok {
				return r, code
			}
			return nil, ExitSUT
		case <-ticker.C:
		}
	}
}

func readReadyReport(path string) (*ReadyReport, int, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, false
	}
	var r ReadyReport
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, 0, false
	}
	if r.Ready {
		return &r, ExitPassed, true
	}
	code := r.ExitCode
	if code == 0 {
		code = ExitSUT
	}
	return &r, code, true
}

// stopChildProcess waits longer than startup stop (3s) + parallel stopAll (5s)
// before escalating to SIGKILL so managed participants are never orphaned.
func stopChildProcess(cmd *exec.Cmd, exited <-chan struct{}) bool {
	sut.SignalGroup(cmd, false)
	select {
	case <-exited:
		return false
	case <-time.After(10 * time.Second):
		sut.SignalGroup(cmd, true)
		<-exited
		return true
	}
}

func renderAlreadyRunning(asJSON bool, out *report.Printer, cfg *config.Config, st *SessionState, status *SessionStatus, reqSeed int64) int {
	liveByName := map[string]ParticipantStatus{}
	for _, p := range status.Participants {
		liveByName[p.Name] = p
		if p.Role == "sut" && !p.Alive {
			code := 0
			if p.ExitCode != nil {
				code = *p.ExitCode
			}
			msg := fmt.Sprintf("live session %s is running, but SUT %q exited with code %d (run `rapide restart` or `rapide up --replace`)", st.SessionID, p.Name, code)
			return emitClientError(out.W, asJSON, "SUT EXITED", msg, ExitSUT)
		}
	}
	if cfg != nil {
		for _, sp := range cfg.Participants {
			if sp.Role == "sut" {
				if _, ok := liveByName[sp.Name]; !ok {
					msg := fmt.Sprintf("live session %s is running, but SUT %q is not running (run `rapide restart` or `rapide up --replace`)", st.SessionID, sp.Name)
					return emitClientError(out.W, asJSON, "SUT EXITED", msg, ExitSUT)
				}
			}
		}
	}
	if asJSON {
		parts := make([]*report.Participant, 0, len(status.Participants))
		for _, p := range status.Participants {
			parts = append(parts, &report.Participant{
				Name:    p.Name,
				Role:    p.Role,
				Command: p.Command,
				URL:     p.URL,
				Port:    p.Port,
				ReadyMS: p.ReadyMS,
				Log:     p.Log,
			})
		}
		return encodeJSONOut(out.W, &ReadyReport{
			Ready:        true,
			Session:      st.public(),
			Participants: parts,
			Proxies:      status.Proxies,
			Capabilities: status.Capabilities,
			ExitCode:     ExitPassed,
		})
	}
	fmt.Fprintf(out.W, "READY  live session %s already running (pid %d, seed %d)\n", st.SessionID, st.PID, st.Seed)
	if status.ConfigStale {
		fmt.Fprintf(out.W, "  note      rapide.yaml changed since this session started; run `rapide up --replace` to reload\n")
	}
	if reqSeed != 0 && reqSeed != st.Seed {
		fmt.Fprintf(out.W, "  note      ignoring --seed %d (running with seed %d; pass --replace to start fresh)\n", reqSeed, st.Seed)
	}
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
	fmt.Fprintf(out.W, "rapide %s · %s · live session %s · seed %d\n", version, out.Abs(cfgPath), r.Session.SessionID, r.Session.Seed)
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
	fmt.Fprintf(out.W, "  timeline  %s\n", out.Abs(r.Session.Timeline))
	fmt.Fprintf(out.W, "  next      rapide do <action> [key=value...] [--expect JSON]\n")
	fmt.Fprintf(out.W, "            rapide step '<sentence>'\n")
	fmt.Fprintf(out.W, "            rapide restart | rapide logs | rapide promote | rapide down\n")
}

// Down stops the active live session and tears down its entire process tree.
func Down(ctx context.Context, o DownOptions) int {
	cwd, _ := os.Getwd()
	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout, false, true)
	if code != ExitPassed {
		return code
	}
	probe := probeSession(ctx, t.outBase, t.cfgPath)
	if probe.err != nil {
		// Only force-stop an unresponsive daemon belonging to THIS project;
		// never touch another project's session (ExitConfig) or on Ctrl-C.
		if probe.exitCode == ExitSUT && probe.state != nil && sessionLockMatches(t.outBase, probe.state.PID, probe.state.SessionID) {
			if err := shutdownSession(ctx, probe.state, t.outBase); err != nil {
				fmt.Fprintf(o.Stdout, "SESSION ERROR\n  %v\n", err)
				return ExitFailed
			}
			fmt.Fprintf(o.Stdout, "STOPPED  live session %s\n", probe.state.SessionID)
			return ExitPassed
		}
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  %v\n", probe.err)
		return probe.exitCode
	}
	if !probe.active {
		fmt.Fprintf(o.Stdout, "no live session is running\n")
		return ExitPassed
	}
	if err := shutdownSession(ctx, probe.state, t.outBase); err != nil {
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  %v\n", err)
		return ExitFailed
	}
	fmt.Fprintf(o.Stdout, "STOPPED  live session %s\n", probe.state.SessionID)
	return ExitPassed
}

// Do runs a single action (core, bundled, or capability) against the live
// session — or directly in-process when the config declares no participants or
// proxies.
func Do(ctx context.Context, o DoOptions) int {
	cwd, _ := os.Getwd()
	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout, o.AsJSON, false)
	if code != ExitPassed {
		return code
	}
	probe := probeSession(ctx, t.outBase, t.cfgPath)
	if probe.err != nil {
		return emitClientError(o.Stdout, o.AsJSON, "SESSION ERROR", probe.err.Error(), probe.exitCode)
	}
	if !probe.active {
		if len(t.cfg.Participants) == 0 && len(t.cfg.Proxies) == 0 {
			return runOneShotAction(ctx, t, o)
		}
		if len(t.cfg.Participants) > 0 {
			names := make([]string, len(t.cfg.Participants))
			for i, p := range t.cfg.Participants {
				names[i] = p.Name
			}
			msg := fmt.Sprintf("no live session is running (project declares participants: %s)\nstart one with: rapide up", strings.Join(names, ", "))
			return emitClientError(o.Stdout, o.AsJSON, "SESSION ERROR", msg, ExitConfig)
		}
		names := make([]string, len(t.cfg.Proxies))
		for i, p := range t.cfg.Proxies {
			names[i] = p.Name
		}
		msg := fmt.Sprintf("no live session is running (project declares proxies: %s)\nstart one with: rapide up", strings.Join(names, ", "))
		return emitClientError(o.Stdout, o.AsJSON, "SESSION ERROR", msg, ExitConfig)
	}

	var spec *actions.Spec
	for _, sp := range probe.status.ActionSpecs {
		if sp.Name == o.Action {
			spec = sp
			break
		}
	}
	params, err := buildDoParams(spec, o)
	if err != nil {
		return emitClientError(o.Stdout, o.AsJSON, "CONFIG ERROR", err.Error(), ExitConfig)
	}
	rawParams, err := json.Marshal(params)
	if err != nil {
		return emitClientError(o.Stdout, o.AsJSON, "CONFIG ERROR", err.Error(), ExitConfig)
	}
	var res ExecResult
	if err := sessionPost(ctx, probe.state, "/do", DoRequest{Action: o.Action, RawParams: rawParams}, &res); err != nil {
		return emitSessionCallError(ctx, o.Stdout, o.AsJSON, err)
	}
	return renderExecResult(t.out, o.AsJSON, &res)
}

// Step runs one Gherkin step sentence in the active live session (or one-shot
// when no participants or proxies are declared).
func Step(ctx context.Context, o StepOptions) int {
	cwd, _ := os.Getwd()
	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout, o.AsJSON, false)
	if code != ExitPassed {
		return code
	}
	probe := probeSession(ctx, t.outBase, t.cfgPath)
	if probe.err != nil {
		return emitClientError(o.Stdout, o.AsJSON, "SESSION ERROR", probe.err.Error(), probe.exitCode)
	}
	if !probe.active {
		if len(t.cfg.Participants) == 0 && len(t.cfg.Proxies) == 0 {
			return runOneShotStep(ctx, t, o)
		}
		return emitClientError(o.Stdout, o.AsJSON, "SESSION ERROR", "no live session is running\nstart one with: rapide up", ExitConfig)
	}
	var res ExecResult
	err := sessionPost(ctx, probe.state, "/step", StepRequest{
		Sentence:     o.Sentence,
		DocString:    o.DocString,
		DocMediaType: o.DocMediaType,
	}, &res)
	if err != nil {
		return emitSessionCallError(ctx, o.Stdout, o.AsJSON, err)
	}
	return renderExecResult(t.out, o.AsJSON, &res)
}

func newOneShotSession(ctx context.Context, t sessionTarget, version string) (*liveSession, func(), *report.RunError, int) {
	vp, runErr, code := loadValidatedProject(ctx, t.cfgPath)
	if code != ExitPassed {
		return nil, nil, runErr, code
	}
	runID := newRunID()
	runDir := filepath.Join(t.outBase, "oneshot-"+runID)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		vp.caps.Close()
		return nil, nil, makeConfigRunError(err), ExitConfig
	}
	ensureOutGitignore(t.outBase)
	pruneOutPrefix(t.outBase, "oneshot-", filepath.Base(runDir))

	startedAt := time.Now()
	r := &run{
		cfg:     vp.cfg,
		rep:     &report.Report{Version: version, RunID: runID, Seed: 1, StartedAt: startedAt, Config: t.cfgPath},
		runDir:  runDir,
		out:     t.out,
		engine:  vp.engine,
		reg:     vp.reg,
		caps:    vp.caps,
		proxies: vp.proxies,
		covSeen: map[string]bool{},
		gapSeen: map[string]bool{},
	}
	if err := r.initBaseScope(); err != nil {
		vp.caps.Close()
		return nil, nil, makeConfigRunError(err), ExitConfig
	}
	tlPath := filepath.Join(runDir, "timeline.jsonl")
	tl := newTimeline(tlPath, startedAt)
	capLog := func(name, line string) {
		tl.add("capability_log", map[string]any{"capability": name, "line": line})
	}
	if err := vp.caps.PrepareRun(runDir, r.base, nil, capLog); err != nil {
		tl.close()
		vp.caps.Close()
		return nil, nil, &report.RunError{Kind: "capability", Message: err.Error()}, ExitSUT
	}
	ls := &liveSession{
		r:         r,
		stepReg:   vp.stepReg,
		tl:        tl,
		state:     &SessionState{SessionID: runID, SessionDir: runDir, Timeline: tlPath},
		startedAt: startedAt,
		partLogs:  map[string][]string{},
	}
	ls.sc = ls.newScenarioState()
	if err := vp.caps.BeforeScenario(ctx, ls.sc.info); err != nil {
		tl.close()
		vp.caps.Close()
		return nil, nil, &report.RunError{Kind: "capability", Message: err.Error()}, ExitSUT
	}
	cleanup := func() {
		vp.caps.Close()
		tl.close()
	}
	return ls, cleanup, nil, ExitPassed
}

func runOneShotAction(ctx context.Context, t sessionTarget, o DoOptions) int {
	ls, cleanup, runErr, code := newOneShotSession(ctx, t, o.Version)
	if code != ExitPassed {
		if runErr != nil {
			if o.AsJSON {
				_ = encodeJSONOut(o.Stdout, map[string]any{"error": runErr, "exit_code": code})
				return code
			}
			t.out.RunError(runErr, "")
		}
		return code
	}
	defer cleanup()

	spec, _ := ls.r.reg.Lookup(o.Action)
	params, err := buildDoParams(spec, o)
	if err != nil {
		return emitClientError(o.Stdout, o.AsJSON, "CONFIG ERROR", err.Error(), ExitConfig)
	}
	res := ls.execAction(ctx, DoRequest{Action: o.Action, Params: params})
	if len(res.Saved) > 0 {
		res.Note = "one-shot mode does not persist saved variables across commands; run `rapide up` for stateful sessions"
	}
	return renderExecResult(t.out, o.AsJSON, &res)
}

func runOneShotStep(ctx context.Context, t sessionTarget, o StepOptions) int {
	ls, cleanup, runErr, code := newOneShotSession(ctx, t, o.Version)
	if code != ExitPassed {
		if runErr != nil {
			if o.AsJSON {
				_ = encodeJSONOut(o.Stdout, map[string]any{"error": runErr, "exit_code": code})
				return code
			}
			t.out.RunError(runErr, "")
		}
		return code
	}
	defer cleanup()

	res := ls.execStep(ctx, StepRequest{Sentence: o.Sentence, DocString: o.DocString, DocMediaType: o.DocMediaType})
	return renderExecResult(t.out, o.AsJSON, &res)
}

// Restart restarts the SUT (or a named participant, or --all) in the active live session.
func Restart(ctx context.Context, o RestartOptions) int {
	cwd, _ := os.Getwd()
	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout, o.AsJSON, true)
	if code != ExitPassed {
		return code
	}
	probe := probeSession(ctx, t.outBase, t.cfgPath)
	if probe.err != nil {
		return emitClientError(o.Stdout, o.AsJSON, "SESSION ERROR", probe.err.Error(), probe.exitCode)
	}
	if !probe.active {
		return emitClientError(o.Stdout, o.AsJSON, "SESSION ERROR", "no live session is running\nstart one with: rapide up", ExitConfig)
	}
	var res RestartResult
	if err := sessionPost(ctx, probe.state, "/restart", RestartRequest{Name: o.Name, All: o.All}, &res); err != nil {
		return emitSessionCallError(ctx, o.Stdout, o.AsJSON, err)
	}
	if o.AsJSON {
		_ = encodeJSONOut(o.Stdout, res)
		return res.ExitCode
	}
	if res.Error != nil {
		t.out.RunError(res.Error, probe.state.SessionDir)
		return res.ExitCode
	}
	for _, p := range res.Restarted {
		t.out.ParticipantReady(p)
	}
	fmt.Fprintf(o.Stdout, "RESTARTED  %d participant%s in %s (fresh segment: vars, proxies, observations, and history cleared)\n",
		len(res.Restarted), plural(len(res.Restarted)), report.Duration(res.DurationMS))
	if res.ConfigStale {
		fmt.Fprintf(o.Stdout, "  note      rapide.yaml changed since this session started; run `rapide up --replace` to reload\n")
	}
	return res.ExitCode
}

// Reset clears session variables, proxy calls, history, and resets capabilities
// without restarting the SUT.
func Reset(ctx context.Context, o ResetOptions) int {
	cwd, _ := os.Getwd()
	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout, o.AsJSON, true)
	if code != ExitPassed {
		return code
	}
	probe := probeSession(ctx, t.outBase, t.cfgPath)
	if probe.err != nil {
		return emitClientError(o.Stdout, o.AsJSON, "SESSION ERROR", probe.err.Error(), probe.exitCode)
	}
	if !probe.active {
		return emitClientError(o.Stdout, o.AsJSON, "SESSION ERROR", "no live session is running\nstart one with: rapide up", ExitConfig)
	}
	var res ResetResult
	if err := sessionPost(ctx, probe.state, "/reset", map[string]any{}, &res); err != nil {
		return emitSessionCallError(ctx, o.Stdout, o.AsJSON, err)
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
	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout, o.AsJSON, true)
	if code != ExitPassed {
		return code
	}
	probe := probeSession(ctx, t.outBase, t.cfgPath)
	if probe.err != nil {
		return emitClientError(o.Stdout, o.AsJSON, "SESSION ERROR", probe.err.Error(), probe.exitCode)
	}
	if !probe.active {
		return emitClientError(o.Stdout, o.AsJSON, "SESSION ERROR", "no live session is running\nstart one with: rapide up", ExitConfig)
	}
	q := fmt.Sprintf("/logs?name=%s&tail=%d&all=%t", url.QueryEscape(o.Name), o.Tail, o.All)
	var res LogsResult
	if err := sessionGet(ctx, probe.state, q, &res); err != nil {
		return emitSessionCallError(ctx, o.Stdout, o.AsJSON, err)
	}
	if res.Error != "" {
		exitCode := res.ExitCode
		if exitCode == 0 {
			exitCode = ExitConfig
		}
		return emitClientError(o.Stdout, o.AsJSON, "LOGS ERROR", res.Error, exitCode)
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
	cfgErr  error
	outBase string
	out     *report.Printer
}

func resolveSessionTarget(cfgFlag, outFlag, cwd string, stdout io.Writer, asJSON, allowPartialConfig bool) (sessionTarget, int) {
	out := &report.Printer{W: stdout, Cwd: cwd, ProjectRoot: cwd}
	cfgPath := cfgFlag
	if cfgPath == "" {
		found, err := config.Find(cwd)
		if err != nil {
			code := emitClientError(stdout, asJSON, "CONFIG ERROR", err.Error(), ExitConfig)
			return sessionTarget{out: out}, code
		}
		cfgPath = found
	}
	cfgAbs, _ := filepath.Abs(cfgPath)
	cfg, err := config.Load(cfgAbs)
	if cfg == nil || (err != nil && !allowPartialConfig) {
		runErr := makeConfigRunError(err)
		if asJSON {
			_ = encodeJSONOut(stdout, map[string]any{"error": runErr, "exit_code": ExitConfig})
			return sessionTarget{out: out}, ExitConfig
		}
		out.RunError(runErr, "")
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
	return sessionTarget{cfgPath: cfgAbs, cfg: cfg, cfgErr: err, outBase: outBase, out: out}, ExitPassed
}

type sessionProbe struct {
	active   bool
	state    *SessionState
	status   *SessionStatus
	err      error
	exitCode int
}

// probeSession checks whether a live session daemon is running for targetCfgAbs.
// It uses the daemon's advisory session.lock to distinguish a genuine live
// daemon from a reused PID, and NEVER deletes session.json while the daemon is alive.
func probeSession(ctx context.Context, outBase, targetCfgAbs string) sessionProbe {
	st, err := readSessionState(outBase)
	if err != nil {
		return sessionProbe{}
	}
	if !sessionDaemonAlive(outBase, st.PID) {
		removeOwnedStateFile(outBase, st.SessionID)
		return sessionProbe{}
	}
	if targetCfgAbs != "" && st.Config != "" && st.Config != targetCfgAbs {
		return sessionProbe{
			state:    st,
			err:      fmt.Errorf("another project's live session (pid %d, config %s) is using %s; pass a separate --out", st.PID, st.Config, outBase),
			exitCode: ExitConfig,
		}
	}
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var status SessionStatus
	if err := sessionGet(qctx, st, "/status", &status); err != nil {
		if ctx.Err() != nil {
			return sessionProbe{state: st, err: ctx.Err(), exitCode: ExitInterrupted}
		}
		if !sessionDaemonAlive(outBase, st.PID) {
			removeOwnedStateFile(outBase, st.SessionID)
			return sessionProbe{}
		}
		return sessionProbe{
			state:    st,
			err:      fmt.Errorf("live session %s (pid %d) is busy or unreachable: %w (run `rapide down` to stop it)", st.SessionID, st.PID, err),
			exitCode: ExitSUT,
		}
	}
	return sessionProbe{active: true, state: st, status: &status}
}

func sessionLockMatches(outBase string, pid int, sessionID string) bool {
	if pid == os.Getpid() {
		return true
	}
	lockPath := filepath.Join(outBase, sessionLockFile)
	if !sut.IsFileLocked(lockPath) {
		return false
	}
	data, err := os.ReadFile(lockPath)
	if err != nil {
		return false
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 2 {
		return false
	}
	return lines[0] == strconv.Itoa(pid) && lines[1] == sessionID
}

func sessionDaemonAlive(outBase string, pid int) bool {
	if !sut.ProcessAlive(pid) {
		return false
	}
	if pid == os.Getpid() {
		return true
	}
	lockPath := filepath.Join(outBase, sessionLockFile)
	if _, err := os.Stat(lockPath); err == nil {
		return sut.IsFileLocked(lockPath)
	}
	return true
}

func shutdownSession(ctx context.Context, st *SessionState, outBase string) error {
	var ack map[string]any
	sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_ = sessionPost(sctx, st, "/shutdown", map[string]any{}, &ack)

	// In-process sessions (tests) share os.Getpid(); wait for cleanup to remove session.json.
	if st.PID == os.Getpid() {
		if waitStateRemoved(outBase, st.SessionID, 5*time.Second) {
			return nil
		}
		return fmt.Errorf("in-process session %s did not finish shutdown", st.SessionID)
	}
	// Give graceful teardown (parallel 5s participant grace + capability close) ample time.
	if waitDaemonExit(outBase, st.PID, 10*time.Second) {
		removeOwnedStateFile(outBase, st.SessionID)
		return nil
	}
	// Never signal a PID unless it still holds our session.lock for this exact sessionID.
	if !sessionLockMatches(outBase, st.PID, st.SessionID) {
		removeOwnedStateFile(outBase, st.SessionID)
		return nil
	}
	sut.SignalPID(st.PID, false)
	if waitDaemonExit(outBase, st.PID, 5*time.Second) {
		removeOwnedStateFile(outBase, st.SessionID)
		return nil
	}
	if !sessionLockMatches(outBase, st.PID, st.SessionID) {
		removeOwnedStateFile(outBase, st.SessionID)
		return nil
	}
	sut.SignalPID(st.PID, true)
	_ = waitDaemonExit(outBase, st.PID, 2*time.Second)
	removeOwnedStateFile(outBase, st.SessionID)
	return fmt.Errorf("live session %s (pid %d) did not stop cleanly and was force-killed; verify no participant processes remain", st.SessionID, st.PID)
}

func waitStateRemoved(outBase, sessionID string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		cur, err := readSessionState(outBase)
		if err != nil || cur.SessionID != sessionID {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

func waitDaemonExit(outBase string, pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !sessionDaemonAlive(outBase, pid) {
			return true
		}
		time.Sleep(40 * time.Millisecond)
	}
	return !sessionDaemonAlive(outBase, pid)
}

func removeOwnedStateFile(outBase, sessionID string) {
	if cur, err := readSessionState(outBase); err == nil && cur.SessionID == sessionID {
		_ = os.Remove(filepath.Join(outBase, sessionStateFile))
	}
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
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	return dec.Decode(out)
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
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	return dec.Decode(out)
}

func emitSessionCallError(ctx context.Context, w io.Writer, asJSON bool, err error) int {
	if ctx.Err() != nil {
		return emitClientError(w, asJSON, "INTERRUPTED", ctx.Err().Error(), ExitInterrupted)
	}
	return emitClientError(w, asJSON, "SESSION ERROR", err.Error(), ExitSUT)
}

func emitClientError(w io.Writer, asJSON bool, heading, msg string, code int) int {
	if asJSON {
		_ = encodeJSONOut(w, map[string]any{"error": msg, "exit_code": code})
		return code
	}
	fmt.Fprintf(w, "%s\n", heading)
	for line := range strings.SplitSeq(strings.TrimRight(msg, "\n"), "\n") {
		fmt.Fprintf(w, "  %s\n", line)
	}
	return code
}

func buildDoParams(spec *actions.Spec, o DoOptions) (map[string]any, error) {
	params := map[string]any{}
	if o.ParamsJSON != "" {
		v, err := decodeJSONOrYAML(o.ParamsJSON)
		if err != nil {
			return nil, fmt.Errorf("--params: invalid JSON/YAML: %w", err)
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil, errors.New("--params must be an object")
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
		v, err := decodeJSONOrYAML(trimmed)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid JSON/YAML: %w", name, err)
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
		return decodeJSONOrYAML(trimmed)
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

// decodeJSONOrYAML parses strict JSON first (preserving int64 precision) and
// falls back to YAML flow/mapping syntax (e.g. `{status: 200}`).
func decodeJSONOrYAML(raw string) (any, error) {
	if v, err := actions.DecodeJSON([]byte(raw)); err == nil {
		return v, nil
	}
	var v any
	if err := yaml.Unmarshal([]byte(raw), &v); err != nil {
		return nil, err
	}
	return normalizeYAMLNumbers(v), nil
}

func normalizeYAMLNumbers(v any) any {
	switch x := v.(type) {
	case int:
		return int64(x)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = normalizeYAMLNumbers(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = normalizeYAMLNumbers(item)
		}
		return out
	default:
		return v
	}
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
		if data, err := json.MarshalIndent(redactValueForOutput(res.Obs), "", "  "); err == nil {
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
			parts = append(parts, fmt.Sprintf("%s = %s", k, match.Format(redactValueForOutput(res.Saved[k]))))
		}
		row("saved", strings.Join(parts, "\n"))
	}
	if res.Note != "" {
		row("note", res.Note)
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
