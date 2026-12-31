package runner

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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

// ServeOptions configures the background live-session daemon (`rapide _serve`).
type ServeOptions struct {
	ConfigPath  string
	OutDir      string
	Seed        int64
	IdleTimeout time.Duration
	ReadyFile   string
	Version     string
}

type validatedProject struct {
	cfg     *config.Config
	engine  *expr.Engine
	reg     *actions.Registry
	proxies map[string]*proxy.Instance
	caps    *capability.Manager
	stepReg *steps.Registry
}

// loadValidatedProject runs the single shared validation pipeline (config,
// capability manifests, step definitions, and action validation) used by live
// sessions and one-shot execution so neither can drift from `rapide run`.
func loadValidatedProject(ctx context.Context, cfgPath string) (*validatedProject, *report.RunError, int) {
	cfg, cfgErr := config.Load(cfgPath)
	if cfg == nil {
		return nil, makeConfigRunError(cfgErr), ExitConfig
	}
	engine, engErr := expr.New()
	if engErr != nil {
		return nil, makeConfigRunError(engErr), ExitConfig
	}
	reg := actions.NewRegistry()
	proxies := map[string]*proxy.Instance{}
	proxyNames := make([]string, 0, len(cfg.Proxies))
	for _, p := range cfg.Proxies {
		proxyNames = append(proxyNames, p.Name)
	}
	proxy.RegisterAction(reg, proxies, proxyNames...)

	problems := make(config.Errors, 0, len(cfg.Capabilities))
	collectConfigErr(&problems, cfg, cfgErr)
	previewBase, varErr := PreviewBaseScope(cfg, engine)
	collectConfigErr(&problems, cfg, varErr)
	caps, capErrs := capability.Load(ctx, cfg, reg, engine, previewBase)
	if ctx.Err() != nil {
		return nil, nil, ExitInterrupted
	}
	problems = append(problems, capErrs...)
	stepReg, stepErr := steps.New(cfg)
	collectConfigErr(&problems, cfg, stepErr)
	problems = append(problems, reg.Validate(cfg)...)
	if len(problems) > 0 {
		problems.Sort()
		return nil, makeConfigRunError(problems), ExitConfig
	}
	return &validatedProject{
		cfg:     cfg,
		engine:  engine,
		reg:     reg,
		proxies: proxies,
		caps:    caps,
		stepReg: stepReg,
	}, nil, ExitPassed
}

func (r *run) isPrimarySUT(spec *config.Participant) bool {
	if spec.Name == "sut" {
		return true
	}
	if spec.Role != "sut" {
		return false
	}
	if r.sutPart != nil && r.sutPart.spec.Name == spec.Name {
		return true
	}
	current, _ := r.base["sut"].(map[string]any)
	return len(current) == 0
}

type liveSession struct {
	r           *run
	stepReg     *steps.Registry
	tl          *timeline // session-scoped timeline; safe to read concurrently
	state       *SessionState
	statePath   string
	lockFile    *os.File
	startedAt   time.Time
	idleTimeout time.Duration
	cancelRun   context.CancelFunc

	execMu       sync.Mutex
	sc           *scenario
	resetSeq     int
	artifactSeq  int
	lastClause   string
	capsPrepared bool
	history      []HistoryEntry

	// metaMu protects lightweight snapshots read by GET /status and GET /logs
	// without blocking behind long-running /do, /step, or /restart calls.
	metaMu       sync.RWMutex
	metaParts    []*runningParticipant
	metaProxies  []ProxyInfo
	metaCaps     []CapabilityInfo
	metaVars     []string
	metaHistLen  int
	metaVerified int
	metaObserved int
	busy         atomic.Bool

	logMu       sync.Mutex
	sutPartName string
	partLogs    map[string][]string
	sutDelta    *[]string

	actMu        sync.Mutex
	lastActivity time.Time

	shutdownOnce sync.Once
	shutdownCh   chan struct{}
	srvDone      chan struct{}
}

// ServeSession runs the live-session daemon until stopped via POST /shutdown,
// a signal, or the idle timeout. It is invoked by `rapide up`.
func ServeSession(ctx context.Context, o ServeOptions) int {
	ls, ready, code := startLiveSession(ctx, o)
	if o.ReadyFile != "" {
		_ = writeJSONAtomic(o.ReadyFile, ready, 0o600)
	}
	if code != ExitPassed || ls == nil {
		return code
	}
	code = ls.serve(ctx)
	ls.cleanup() //nolint:contextcheck // Teardown must finish even when context is cancelled.
	return code
}

func startLiveSession(ctx context.Context, o ServeOptions) (*liveSession, *ReadyReport, int) {
	cfgAbs, _ := filepath.Abs(o.ConfigPath)
	vp, runErr, code := loadValidatedProject(ctx, cfgAbs)
	if code != ExitPassed {
		return nil, &ReadyReport{Error: runErr, ExitCode: code}, code
	}

	seed := o.Seed
	if seed == 0 {
		n, _ := rand.Int(rand.Reader, big.NewInt(999999))
		seed = n.Int64() + 1
	}
	outBase := o.OutDir
	if outBase == "" {
		outBase = filepath.Join(vp.cfg.Dir, "out")
	}
	outBase, _ = filepath.Abs(outBase)
	sessionID := newRunID()
	sessionDir := filepath.Join(outBase, "session-"+sessionID)
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		e := makeConfigRunError(err)
		return nil, &ReadyReport{Error: e, ExitCode: ExitConfig}, ExitConfig
	}
	ensureOutGitignore(outBase)
	pruneOutPrefix(outBase, "session-", filepath.Base(sessionDir))

	lockFile, lockErr := sut.LockFile(filepath.Join(outBase, sessionLockFile))
	if lockErr != nil {
		e := &report.RunError{Kind: "config", Message: "another live session already holds " + filepath.Join(outBase, sessionLockFile)}
		return nil, &ReadyReport{Error: e, ExitCode: ExitConfig}, ExitConfig
	}
	if lockFile != nil {
		_ = lockFile.Truncate(0)
		_, _ = fmt.Fprintf(lockFile, "%d\n%s\n", os.Getpid(), sessionID)
		_ = lockFile.Sync()
	}

	startedAt := time.Now()
	rep := &report.Report{Version: o.Version, RunID: sessionID, Seed: seed, StartedAt: startedAt, Config: cfgAbs}
	r := &run{
		cfg:               vp.cfg,
		rep:               rep,
		runDir:            sessionDir,
		out:               &report.Printer{W: io.Discard, Cwd: vp.cfg.ProjectRoot, ProjectRoot: vp.cfg.ProjectRoot},
		engine:            vp.engine,
		reg:               vp.reg,
		caps:              vp.caps,
		proxies:           vp.proxies,
		participantsScope: map[string]any{},
		proxiesScope:      map[string]any{},
		covSeen:           map[string]bool{},
		gapSeen:           map[string]bool{},
	}
	if err := r.initBaseScope(); err != nil {
		lockFile.Close()
		e := makeConfigRunError(err)
		return nil, &ReadyReport{Error: e, ExitCode: ExitConfig}, ExitConfig
	}

	tl := newTimeline(filepath.Join(sessionDir, "timeline.jsonl"), startedAt)
	runCtx, cancelRun := context.WithCancel(ctx)
	ls := &liveSession{
		r:            r,
		stepReg:      vp.stepReg,
		tl:           tl,
		statePath:    filepath.Join(outBase, sessionStateFile),
		lockFile:     lockFile,
		startedAt:    startedAt,
		idleTimeout:  o.IdleTimeout,
		cancelRun:    cancelRun,
		partLogs:     map[string][]string{},
		lastActivity: startedAt,
		shutdownCh:   make(chan struct{}),
		srvDone:      make(chan struct{}),
	}

	if envErr, envCode := ls.startEnvironment(runCtx); envErr != nil {
		cancelRun()
		tl.close()
		r.stopAll() //nolint:contextcheck // Teardown must run even if startup context was cancelled.
		lockFile.Close()
		return nil, &ReadyReport{Error: envErr, ExitCode: envCode}, envCode
	}

	ls.sc = ls.newScenarioState()
	if err := ls.r.caps.BeforeScenario(runCtx, ls.sc.info); err != nil {
		cancelRun()
		tl.close()
		r.stopAll() //nolint:contextcheck // Teardown must run even if startup context was cancelled.
		lockFile.Close()
		e := &report.RunError{Kind: "capability", Message: err.Error()}
		return nil, &ReadyReport{Error: e, ExitCode: ExitSUT}, ExitSUT
	}
	ls.syncMetadata()

	token := randomToken()
	ln, err := new(net.ListenConfig).Listen(runCtx, "tcp", "127.0.0.1:0")
	if err != nil {
		cancelRun()
		tl.close()
		r.stopAll() //nolint:contextcheck // Teardown must run even if startup context was cancelled.
		lockFile.Close()
		e := &report.RunError{Kind: "participant", Message: fmt.Sprintf("session listen: %v", err)}
		return nil, &ReadyReport{Error: e, ExitCode: ExitSUT}, ExitSUT
	}
	ls.state = &SessionState{
		SessionID:   sessionID,
		PID:         os.Getpid(),
		URL:         "http://" + ln.Addr().String(),
		Token:       token,
		Config:      cfgAbs,
		ConfigHash:  configFingerprint(cfgAbs),
		ProjectRoot: vp.cfg.ProjectRoot,
		SessionDir:  sessionDir,
		Timeline:    filepath.Join(sessionDir, "timeline.jsonl"),
		StartedAt:   startedAt,
		Seed:        seed,
	}
	if err := writeJSONAtomic(ls.statePath, ls.state, 0o600); err != nil {
		ln.Close()
		cancelRun()
		tl.close()
		r.stopAll() //nolint:contextcheck // Teardown must run even if startup context was cancelled.
		lockFile.Close()
		e := makeConfigRunError(err)
		return nil, &ReadyReport{Error: e, ExitCode: ExitConfig}, ExitConfig
	}

	srv := ls.newHTTPServer(runCtx)
	go func() { _ = srv.Serve(ln) }()
	go ls.watchShutdown(runCtx, srv)

	ready := &ReadyReport{
		Ready:        true,
		Session:      ls.state.public(),
		Participants: r.rep.Participants,
		Proxies:      ls.proxyInfos(),
		Capabilities: ls.capabilityInfos(),
		ExitCode:     ExitPassed,
	}
	return ls, ready, ExitPassed
}

func (r *run) initBaseScope() error {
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
		return err
	}
	r.base["vars"] = vars
	return nil
}

func (ls *liveSession) startEnvironment(ctx context.Context) (*report.RunError, int) {
	var serviceSpecs, sutSpecs []*config.Participant
	for _, p := range ls.r.cfg.Participants {
		if p.Role == "sut" {
			sutSpecs = append(sutSpecs, p)
		} else {
			serviceSpecs = append(serviceSpecs, p)
		}
	}
	for _, sp := range serviceSpecs {
		if runErr, code := ls.launchParticipant(ctx, sp); runErr != nil {
			return runErr, code
		}
	}
	if err := ls.r.startProxies(ctx); err != nil {
		return &report.RunError{Kind: "participant", Message: err.Error()}, ExitSUT
	}
	ls.attachProxyTimelines()
	for _, sp := range sutSpecs {
		if runErr, code := ls.launchParticipant(ctx, sp); runErr != nil {
			return runErr, code
		}
	}
	capLog := func(name, line string) {
		ls.recordLogLine("cap-"+name, line)
		ls.tl.add("capability_log", map[string]any{"capability": name, "line": line})
	}
	if err := ls.r.caps.PrepareRun(ls.r.runDir, ls.r.base, nil, capLog); err != nil {
		return &report.RunError{Kind: "capability", Message: err.Error()}, ExitSUT
	}
	ls.capsPrepared = true
	return nil, ExitPassed
}

func (ls *liveSession) attachProxyTimelines() {
	for _, prx := range ls.r.proxyOrder {
		prx.OnCall(func(c proxy.Call) {
			ls.tl.add("proxy_http", c)
		})
	}
}

func (ls *liveSession) launchParticipant(ctx context.Context, sp *config.Participant) (*report.RunError, int) {
	rp, err := ls.r.startParticipant(ctx, sp)
	if err != nil {
		kind := "participant"
		if sp.Role == "sut" {
			kind = "sut"
		}
		e := &report.RunError{Kind: kind, Participant: sp.Name, Message: err.Error()}
		if rp != nil && rp.rep != nil {
			e.Command = ls.r.out.Command(rp.rep.Command) + "  (in " + ls.r.out.Abs(rp.rep.Dir) + ")"
		}
		if rp != nil && rp.proc != nil {
			e.SUTLog = rp.proc.Tail(30)
			rp.proc.Stop(3 * time.Second)
		}
		if rp != nil {
			cleanupDir(rp.freshDir)
		}
		if ctx.Err() != nil {
			return e, ExitInterrupted
		}
		return e, ExitSUT
	}
	ls.r.participants = append(ls.r.participants, rp)
	ls.r.rep.Participants = append(ls.r.rep.Participants, rp.rep)
	if sp.Role == "sut" && ls.r.sutPart == nil {
		ls.r.sutPart = rp
		ls.logMu.Lock()
		ls.sutPartName = sp.Name
		ls.logMu.Unlock()
	}
	ls.attachParticipantLog(rp)
	return nil, ExitPassed
}

func (ls *liveSession) attachParticipantLog(rp *runningParticipant) {
	name := rp.spec.Name
	// Backfill any lines printed during startup before OnLine was registered.
	if startup := rp.proc.Tail(200); len(startup) > 0 {
		ls.logMu.Lock()
		ls.partLogs[name] = append(ls.partLogs[name], startup...)
		isSUT := name == ls.sutPartName
		ls.logMu.Unlock()
		for _, line := range startup {
			ls.logToTimeline(name, isSUT, line)
		}
	}
	rp.proc.OnLine(func(line string) {
		ls.recordLogLine(name, line)
		ls.logMu.Lock()
		isSUT := name == ls.sutPartName
		if isSUT && ls.sutDelta != nil {
			*ls.sutDelta = append(*ls.sutDelta, line)
		}
		ls.logMu.Unlock()
		ls.logToTimeline(name, isSUT, line)
	})
}

func (ls *liveSession) logToTimeline(name string, isSUT bool, line string) {
	if isSUT {
		ls.tl.add("sut_log", map[string]any{"line": line})
	} else {
		ls.tl.add("participant_log", map[string]any{"participant": name, "line": line})
	}
}

func (ls *liveSession) recordLogLine(name, line string) {
	ls.logMu.Lock()
	defer ls.logMu.Unlock()
	ls.partLogs[name] = append(ls.partLogs[name], line)
	if len(ls.partLogs[name]) > 2000 {
		ls.partLogs[name] = ls.partLogs[name][len(ls.partLogs[name])-2000:]
	}
}

func (ls *liveSession) newScenarioState() *scenario {
	uri := fmt.Sprintf("session:%s#%d", ls.r.rep.RunID, ls.resetSeq)
	tid, tp := traceIDs(ls.r.rep.Seed, uri, ls.resetSeq+1)
	u := uid(ls.r.rep.Seed, uri, ls.resetSeq+1)
	scInfo := map[string]any{
		"name":    "live session",
		"feature": "session",
		"uri":     uri,
		"line":    int64(ls.resetSeq + 1),
		"tags":    []any{},
	}
	ls.tl.add("session_segment", map[string]any{"segment": ls.resetSeq, "uid": u, "trace_id": tid})
	return &scenario{
		r:           ls.r,
		uid:         u,
		traceID:     tid,
		traceparent: tp,
		scenarioDir: ls.r.runDir,
		info:        scInfo,
		vars:        map[string]any{"request_headers": map[string]any{}},
		aliases:     map[string]any{},
		aliasEv:     map[string][]actions.EvidenceItem{},
		aliasObsID:  map[string]uint64{},
		timeline:    ls.tl,
		artifactSeq: ls.artifactSeq,
		res:         &report.Scenario{Name: "live session", Feature: "session", URI: uri, Timeline: "timeline.jsonl"},
	}
}

func (ls *liveSession) clearObservations() {
	if ls.sc == nil {
		return
	}
	ls.sc.lastObs = nil
	ls.sc.lastEv = nil
	ls.sc.lastObsID = 0
	ls.sc.aliases = map[string]any{}
	ls.sc.aliasEv = map[string][]actions.EvidenceItem{}
	ls.sc.aliasObsID = map[string]uint64{}
}

func (ls *liveSession) syncMetadata() {
	saved := make([]string, 0, len(ls.sc.vars))
	for k := range ls.sc.vars {
		if k == "request_headers" {
			continue
		}
		saved = append(saved, k)
	}
	sort.Strings(saved)
	verified, observed := countHistory(ls.history)
	parts := append([]*runningParticipant(nil), ls.r.participants...)
	proxies := ls.proxyInfos()
	caps := ls.capabilityInfos()

	ls.metaMu.Lock()
	ls.metaParts = parts
	ls.metaProxies = proxies
	ls.metaCaps = caps
	ls.metaVars = saved
	ls.metaHistLen = len(ls.history)
	ls.metaVerified = verified
	ls.metaObserved = observed
	ls.metaMu.Unlock()
}

func (ls *liveSession) serve(ctx context.Context) int {
	select {
	case <-ls.shutdownCh:
		return ExitPassed
	case <-ctx.Done():
		ls.triggerShutdown()
		return ExitInterrupted
	}
}

func (ls *liveSession) watchShutdown(ctx context.Context, srv *http.Server) {
	defer close(ls.srvDone)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ls.shutdownCh:
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			if err := srv.Shutdown(sctx); err != nil {
				_ = srv.Close()
			}
			cancel()
			return
		case <-ctx.Done():
			ls.triggerShutdown()
		case <-ticker.C:
			if ls.idleTimeout > 0 && !ls.busy.Load() {
				ls.actMu.Lock()
				idle := time.Since(ls.lastActivity)
				ls.actMu.Unlock()
				if idle >= ls.idleTimeout {
					ls.triggerShutdown()
				}
			}
		}
	}
}

func (ls *liveSession) triggerShutdown() {
	ls.shutdownOnce.Do(func() {
		if ls.cancelRun != nil {
			ls.cancelRun()
		}
		close(ls.shutdownCh)
	})
}

func (ls *liveSession) touch() {
	ls.actMu.Lock()
	ls.lastActivity = time.Now()
	ls.actMu.Unlock()
}

func (ls *liveSession) cleanup() {
	<-ls.srvDone
	ls.execMu.Lock()
	defer ls.execMu.Unlock()
	ls.r.stopAll()
	if ls.tl != nil {
		ls.tl.close()
	}
	// Remove state file only if it still belongs to this session.
	if ls.state != nil && ls.statePath != "" {
		if cur, err := readSessionState(filepath.Dir(ls.statePath)); err == nil && cur.SessionID == ls.state.SessionID {
			_ = os.Remove(ls.statePath)
		}
	}
	if ls.lockFile != nil {
		ls.lockFile.Close()
	}
}

func (ls *liveSession) newHTTPServer(baseCtx context.Context) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", ls.authed(ls.handleStatus))
	mux.HandleFunc("POST /do", ls.authed(ls.handleDo))
	mux.HandleFunc("POST /step", ls.authed(ls.handleStep))
	mux.HandleFunc("POST /restart", ls.authed(ls.handleRestart))
	mux.HandleFunc("POST /reset", ls.authed(ls.handleReset))
	mux.HandleFunc("GET /logs", ls.authed(ls.handleLogs))
	mux.HandleFunc("GET /history", ls.authed(ls.handleHistory))
	mux.HandleFunc("POST /shutdown", ls.authed(ls.handleShutdown))
	return &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
	}
}

func (ls *liveSession) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ls.touch()
		want := "Bearer " + ls.state.Token
		got := r.Header.Get("Authorization")
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// handleStatus never blocks on execMu so `rapide status` stays instant even
// during long-running `--within` polls or SUT restarts.
func (ls *liveSession) handleStatus(w http.ResponseWriter, _ *http.Request) {
	ls.metaMu.RLock()
	parts := ls.snapshotParticipantStatuses(ls.metaParts)
	proxies := append([]ProxyInfo(nil), ls.metaProxies...)
	caps := append([]CapabilityInfo(nil), ls.metaCaps...)
	saved := append([]string(nil), ls.metaVars...)
	histLen := ls.metaHistLen
	verified := ls.metaVerified
	observed := ls.metaObserved
	ls.metaMu.RUnlock()

	stale := ls.isConfigStale()
	st := SessionStatus{
		Running:       true,
		Busy:          ls.busy.Load(),
		SessionID:     ls.state.SessionID,
		PID:           ls.state.PID,
		StartedAt:     ls.startedAt,
		UptimeMS:      time.Since(ls.startedAt).Milliseconds(),
		Seed:          ls.state.Seed,
		Config:        ls.state.Config,
		ConfigStale:   stale,
		SessionDir:    ls.state.SessionDir,
		Timeline:      ls.state.Timeline,
		Participants:  parts,
		Proxies:       proxies,
		Capabilities:  caps,
		ActionSpecs:   ls.r.reg.Specs(),
		SavedVars:     saved,
		HistoryCount:  histLen,
		VerifiedCount: verified,
		ObservedCount: observed,
	}
	writeJSONResponse(w, st)
}

func (ls *liveSession) handleDo(w http.ResponseWriter, r *http.Request) {
	var req DoRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONResponse(w, ExecResult{
			Status:   "error",
			ExitCode: ExitConfig,
			Error:    &report.StepError{Kind: "error", Message: "invalid request: " + err.Error()},
		})
		return
	}
	if len(req.RawParams) > 0 && string(req.RawParams) != "null" {
		decoded, err := actions.DecodeJSON(req.RawParams)
		if err != nil {
			writeJSONResponse(w, ExecResult{
				Status:   "error",
				ExitCode: ExitConfig,
				Error:    &report.StepError{Kind: "error", Message: "invalid params JSON: " + err.Error()},
			})
			return
		}
		m, ok := decoded.(map[string]any)
		if !ok {
			writeJSONResponse(w, ExecResult{
				Status:   "error",
				ExitCode: ExitConfig,
				Error:    &report.StepError{Kind: "error", Message: "params must be a JSON object"},
			})
			return
		}
		req.Params = m
	}
	ls.execMu.Lock()
	ls.busy.Store(true)
	defer func() {
		ls.syncMetadata()
		ls.touch()
		ls.busy.Store(false)
		ls.execMu.Unlock()
	}()
	res := ls.execAction(r.Context(), req)
	writeJSONResponse(w, res)
}

func (ls *liveSession) execAction(ctx context.Context, req DoRequest) ExecResult {
	start := time.Now()
	res := ExecResult{Action: req.Action, Timeline: ls.state.Timeline}
	if exited, msg, logTail := ls.checkSUTExited(); exited {
		res.Status = "sut_exited"
		res.ExitCode = ExitSUT
		res.SUTLog = logTail
		res.Error = &report.StepError{Kind: "error", Message: msg}
		return res
	}
	params := req.Params
	if params == nil {
		params = map[string]any{}
	}
	act := &config.Action{Name: req.Action, Params: params, Source: "cli"}
	spec, _ := ls.r.reg.Lookup(req.Action)
	if err := ls.r.reg.ValidateAction(act); err != nil {
		if spec != nil && spec.Observes {
			ls.clearObservations()
		}
		res.Status = "error"
		res.ExitCode = ExitConfig
		res.Error = &report.StepError{Kind: "error", Message: err.Error(), Action: req.Action}
		return res
	}

	ls.sc.stepAssertions = 0
	ls.sc.currentAction = act
	ls.sc.step = expr.Scope{"docstring": nil, "table": nil}
	prevArt := len(ls.sc.res.Artifacts)
	prevGap := len(ls.sc.res.Gaps)
	prevProxy := ls.snapshotProxyCounts()
	prevVars := deepCloneMap(ls.sc.vars)
	deltaLogs := ls.beginSUTDelta()
	ls.tl.add("action", map[string]any{"action": act.Name, "source": "session"})

	err := ls.r.reg.Run(ctx, ls.sc, act)

	ls.artifactSeq = ls.sc.artifactSeq
	res.DurationMS = time.Since(start).Milliseconds()
	res.Assertions = ls.sc.stepAssertions
	res.SUTLog = ls.endSUTDelta(deltaLogs)
	res.ProxyCalls = ls.diffProxyCalls(prevProxy)
	res.Artifacts = ls.absArtifacts(ls.sc.res.Artifacts[prevArt:])
	res.Gaps = append([]string(nil), ls.sc.res.Gaps[prevGap:]...)
	ls.sc.currentAction = nil

	if ctx.Err() != nil {
		ls.sc.vars = prevVars
		if spec != nil && spec.Observes {
			ls.clearObservations()
		}
		res.Status = "error"
		res.ExitCode = ExitInterrupted
		res.Error = &report.StepError{Kind: "error", Message: ctx.Err().Error(), Action: req.Action}
		return res
	}
	if exited, msg, logTail := ls.checkSUTExited(); exited {
		ls.sc.vars = prevVars
		ls.clearObservations()
		res.Status = "sut_exited"
		res.ExitCode = ExitSUT
		res.SUTLog = logTail
		res.Error = &report.StepError{Kind: "error", Message: msg}
		return res
	}
	if err != nil {
		ls.sc.vars = prevVars
		if spec != nil && spec.Observes {
			// Clear observations on any failed observing action so a subsequent
			// expect.response cannot verify an unrecorded or older observation.
			ls.clearObservations()
		}
		se := stepError(err, act)
		sanitizeStepError(ls.sc, se)
		res.Error = se
		if se.Kind == "assertion" || se.Kind == "vacuous" {
			res.Status = "failed"
		} else {
			res.Status = "error"
		}
		res.ExitCode = ExitFailed
		ls.tl.add("action_failed", se)
		return res
	}

	if spec != nil && spec.Observes {
		obs, ev := ls.sc.LastObservation()
		res.Obs = redactValueForOutput(obs)
		for _, item := range ev {
			res.Evidence = append(res.Evidence, report.EvidenceItem{Label: item.Label, Value: item.Value})
		}
	}
	res.Saved = ls.savedPreview(req.Action, params)
	switch {
	case res.Assertions > 0:
		res.Status = "verified"
		ls.lastClause = "then"
	case spec != nil && spec.Observes:
		res.Status = "observed"
		ls.lastClause = "when"
	default:
		res.Status = "ok"
	}
	if ls.isConfigStale() {
		res.Note = "rapide.yaml or steps changed since this session started; run `rapide up --replace` to reload"
	}
	res.ExitCode = ExitPassed
	if rawParams, mErr := json.Marshal(params); mErr == nil {
		ls.history = append(ls.history, HistoryEntry{
			Kind:       "action",
			Action:     req.Action,
			RawParams:  rawParams,
			Assertions: res.Assertions,
			Status:     res.Status,
		})
	}
	return res
}

func sanitizeStepError(sc *scenario, se *report.StepError) {
	if se == nil || se.Message == "" {
		return
	}
	san := sc.SanitizeMismatches([]match.Mismatch{{Reason: se.Message}}, nil)
	if len(san) > 0 {
		se.Message = san[0].Reason
	}
}

func (ls *liveSession) handleStep(w http.ResponseWriter, r *http.Request) {
	var req StepRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONResponse(w, ExecResult{
			Status:   "error",
			ExitCode: ExitConfig,
			Error:    &report.StepError{Kind: "error", Message: "invalid request: " + err.Error()},
		})
		return
	}
	ls.execMu.Lock()
	ls.busy.Store(true)
	defer func() {
		ls.syncMetadata()
		ls.touch()
		ls.busy.Store(false)
		ls.execMu.Unlock()
	}()
	res := ls.execStep(r.Context(), req)
	writeJSONResponse(w, res)
}

func (ls *liveSession) execStep(ctx context.Context, req StepRequest) ExecResult {
	start := time.Now()
	kw, clause, text := splitStepSentence(req.Sentence)
	res := ExecResult{Sentence: kw + text, Timeline: ls.state.Timeline}
	if exited, msg, logTail := ls.checkSUTExited(); exited {
		res.Status = "sut_exited"
		res.ExitCode = ExitSUT
		res.SUTLog = logTail
		res.Error = &report.StepError{Kind: "error", Message: msg}
		return res
	}
	m, err := ls.stepReg.Find(text)
	if err != nil {
		res.Status = "undefined"
		res.ExitCode = ExitConfig
		res.RunError = buildUndefinedStepError(kw, text, err)
		return res
	}
	res.Pattern = m.Def.Pattern
	res.Definition = m.Def.Source

	// Inherit clause for And/But, or fall back to the step definition's keyword
	// so omitting "Then" can never bypass the vacuity gate.
	effectiveClause := clause
	if effectiveClause == "" {
		if kw == "And " || kw == "But " {
			effectiveClause = ls.lastClause
		}
		if effectiveClause == "" && m.Def.Keyword != "step" {
			effectiveClause = m.Def.Keyword
		}
	}
	if effectiveClause != "" {
		ls.lastClause = effectiveClause
	}

	st := &feature.Step{Keyword: kw, Clause: effectiveClause, Text: text, Line: 1}
	if req.DocString != "" {
		st.DocString = &feature.DocString{Content: req.DocString, MediaType: req.DocMediaType}
	}
	stepRes := &report.Step{Keyword: kw, Text: text, Line: 1, Pattern: m.Def.Pattern, Definition: m.Def.Source}
	prevObsSeq := ls.sc.obsSeq
	prevArt := len(ls.sc.res.Artifacts)
	prevGap := len(ls.sc.res.Gaps)
	prevProxy := ls.snapshotProxyCounts()
	prevVars := deepCloneMap(ls.sc.vars)
	deltaLogs := ls.beginSUTDelta()
	tlText := text
	if _, _, redacted := parseSensitiveHeaderStep(kw + text); redacted {
		tlText = "(redacted sensitive header step)"
	}
	ls.tl.add("step", map[string]any{"keyword": kw, "clause": effectiveClause, "text": tlText, "definition": m.Def.Source})

	runErr := ls.sc.runStep(ctx, st, m.Args, m.Def, stepRes)

	ls.artifactSeq = ls.sc.artifactSeq
	res.DurationMS = time.Since(start).Milliseconds()
	res.Assertions = ls.sc.stepAssertions
	res.SUTLog = ls.endSUTDelta(deltaLogs)
	res.ProxyCalls = ls.diffProxyCalls(prevProxy)
	res.Artifacts = ls.absArtifacts(ls.sc.res.Artifacts[prevArt:])
	res.Gaps = append([]string(nil), ls.sc.res.Gaps[prevGap:]...)

	if ctx.Err() != nil {
		ls.sc.vars = prevVars
		ls.clearObservations()
		res.Status = "error"
		res.ExitCode = ExitInterrupted
		res.Error = &report.StepError{Kind: "error", Message: ctx.Err().Error()}
		return res
	}
	if exited, msg, logTail := ls.checkSUTExited(); exited {
		ls.sc.vars = prevVars
		ls.clearObservations()
		res.Status = "sut_exited"
		res.ExitCode = ExitSUT
		res.SUTLog = logTail
		res.Error = &report.StepError{Kind: "error", Message: msg}
		return res
	}
	if runErr != nil {
		// Roll back saved vars from failed steps so follow-up checks and `promote`
		// never depend on an unrecorded failing step; only keep a prior recorded
		// observation when this step failed purely on an assertion without a new
		// observation or transport error.
		ls.sc.vars = prevVars
		pureAssertionFail := stepRes.Error != nil && stepRes.Error.Kind == "assertion" && ls.sc.obsSeq == prevObsSeq
		if !pureAssertionFail {
			ls.clearObservations()
		}
		res.Error = stepRes.Error
		if res.Error != nil && (res.Error.Kind == "assertion" || res.Error.Kind == "vacuous") {
			res.Status = "failed"
		} else {
			res.Status = "error"
		}
		res.ExitCode = ExitFailed
		ls.tl.add("step_failed", res.Error)
		return res
	}
	if ls.sc.obsSeq > prevObsSeq {
		obs, ev := ls.sc.LastObservation()
		res.Obs = redactValueForOutput(obs)
		for _, item := range ev {
			res.Evidence = append(res.Evidence, report.EvidenceItem{Label: item.Label, Value: item.Value})
		}
	}
	switch {
	case res.Assertions > 0:
		res.Status = "verified"
	case ls.sc.obsSeq > prevObsSeq:
		res.Status = "observed"
	default:
		res.Status = "ok"
	}
	if ls.isConfigStale() {
		res.Note = "rapide.yaml or steps changed since this session started; run `rapide up --replace` to reload"
	}
	res.ExitCode = ExitPassed
	ls.history = append(ls.history, HistoryEntry{
		Kind:         "step",
		Sentence:     strings.TrimSpace(kw + text),
		DocString:    req.DocString,
		DocMediaType: req.DocMediaType,
		Assertions:   res.Assertions,
		Status:       res.Status,
	})
	return res
}

func (ls *liveSession) handleRestart(w http.ResponseWriter, r *http.Request) {
	var req RestartRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	ls.execMu.Lock()
	ls.busy.Store(true)
	defer func() {
		ls.syncMetadata()
		ls.touch()
		ls.busy.Store(false)
		ls.execMu.Unlock()
	}()
	if r.Context().Err() != nil {
		writeJSONResponse(w, RestartResult{ExitCode: ExitInterrupted})
		return
	}
	start := time.Now()
	restarted, runErr, code := ls.restartParticipants(r.Context(), req)
	stale := ls.isConfigStale()
	writeJSONResponse(w, RestartResult{
		Restarted:    restarted,
		Proxies:      ls.proxyInfos(),
		ConfigStale:  stale,
		Error:        runErr,
		ExitCode:     code,
		DurationMS:   time.Since(start).Milliseconds(),
		Participants: ls.snapshotParticipantStatuses(ls.r.participants),
	})
}

func (ls *liveSession) restartParticipants(ctx context.Context, req RestartRequest) ([]*report.Participant, *report.RunError, int) {
	// Validate target names BEFORE mutating session state or writing timeline.
	var targets []*config.Participant
	if !req.All {
		targets = ls.selectRestartTargets(req.Name)
		if len(targets) == 0 {
			msg := fmt.Sprintf("unknown participant %q", req.Name)
			if req.Name == "" {
				msg = "no sut participant declared to restart (pass --all to restart everything)"
			}
			return nil, &report.RunError{Kind: "config", Message: msg}, ExitConfig
		}
	}

	// Record restart and stop old target(s) BEFORE resetting proxy recordings so
	// late webhooks emitted during old-process teardown never bleed into the new segment.
	ls.tl.add("restart", map[string]any{"name": req.Name, "all": req.All})

	if req.All {
		ls.r.stopAll() //nolint:contextcheck // Teardown must finish before resetting segment state.
		ls.capsPrepared = false
		ls.resetSegmentState()
		return ls.restartAll(ctx)
	}

	prevPorts, prevURLs, prevDirs := ls.stopTargetsForRestart(targets)
	ls.resetSegmentState()

	var restarted []*report.Participant
	serviceURLChanged := false
	anyEnvChanged := !ls.capsPrepared
	for _, spec := range targets {
		rep, urlChanged, dirChanged, runErr, code := ls.startRestartedParticipant(ctx, spec, prevPorts[spec.Name], prevURLs[spec.Name], prevDirs[spec.Name])
		if runErr != nil {
			return restarted, runErr, code
		}
		if urlChanged || dirChanged {
			anyEnvChanged = true
		}
		if urlChanged && spec.Role != "sut" {
			serviceURLChanged = true
		}
		restarted = append(restarted, rep)
	}
	if serviceURLChanged && len(ls.r.proxyOrder) > 0 {
		if err := ls.refreshProxies(ctx); err != nil {
			return restarted, &report.RunError{Kind: "participant", Message: err.Error()}, ExitSUT
		}
		anyEnvChanged = true
	}
	if serviceURLChanged {
		deps, runErr, code := ls.restartDependentSUTs(ctx, prevPorts)
		restarted = append(restarted, deps...)
		if runErr != nil {
			return restarted, runErr, code
		}
	}
	if anyEnvChanged {
		if err := ls.reloadRunCapabilities(ctx); err != nil {
			return restarted, &report.RunError{Kind: "capability", Message: err.Error()}, ExitSUT
		}
	} else if err := ls.r.caps.BeforeScenario(ctx, ls.sc.info); err != nil {
		return restarted, &report.RunError{Kind: "capability", Message: err.Error()}, ExitSUT
	}
	return restarted, nil, ExitPassed
}

func (ls *liveSession) restartDependentSUTs(ctx context.Context, alreadyRestarted map[string]int) ([]*report.Participant, *report.RunError, int) {
	var restarted []*report.Participant
	for _, sutSpec := range ls.selectRestartTargets("") {
		if alreadyRestarted[sutSpec.Name] != 0 {
			continue
		}
		sp, su, sd := ls.stopTargetsForRestart([]*config.Participant{sutSpec})
		rep, _, _, runErr, code := ls.startRestartedParticipant(ctx, sutSpec, sp[sutSpec.Name], su[sutSpec.Name], sd[sutSpec.Name])
		if runErr != nil {
			return restarted, runErr, code
		}
		restarted = append(restarted, rep)
	}
	return restarted, nil, ExitPassed
}

func (ls *liveSession) stopTargetsForRestart(targets []*config.Participant) (ports map[string]int, urls, dirs map[string]string) {
	ports = map[string]int{}
	urls = map[string]string{}
	dirs = map[string]string{}
	for _, spec := range targets {
		if _, old := ls.findParticipantIndex(spec.Name); old != nil {
			ports[spec.Name] = old.rep.Port
			urls[spec.Name] = old.rep.URL
			dirs[spec.Name] = old.rep.Dir
			if old.proc != nil {
				old.proc.Stop(5 * time.Second)
			}
			cleanupDir(old.freshDir)
		}
	}
	return ports, urls, dirs
}

func (ls *liveSession) resetSegmentState() {
	ls.resetSeq++
	ls.lastClause = ""
	ls.history = nil
	for _, prx := range ls.r.proxyOrder {
		prx.Reset()
	}
	ls.r.caps.AfterScenario()
	ls.sc = ls.newScenarioState()
}

func (ls *liveSession) restartAll(ctx context.Context) ([]*report.Participant, *report.RunError, int) {
	ls.r.participants = nil
	ls.r.sutPart = nil
	ls.r.rep.Participants = nil
	ls.r.proxyOrder = nil
	clear(ls.r.proxies)
	if err := ls.r.initBaseScope(); err != nil {
		return nil, makeConfigRunError(err), ExitConfig
	}
	if runErr, code := ls.startEnvironment(ctx); runErr != nil {
		return nil, runErr, code
	}
	if err := ls.r.caps.BeforeScenario(ctx, ls.sc.info); err != nil {
		return ls.r.rep.Participants, &report.RunError{Kind: "capability", Message: err.Error()}, ExitSUT
	}
	return ls.r.rep.Participants, nil, ExitPassed
}

func (ls *liveSession) startRestartedParticipant(ctx context.Context, spec *config.Participant, oldPort int, oldURL, oldDir string) (*report.Participant, bool, bool, *report.RunError, int) {
	idx, _ := ls.findParticipantIndex(spec.Name)
	rp, err := ls.startParticipantPreservePort(ctx, spec, oldPort)
	if err != nil {
		kind := "participant"
		if spec.Role == "sut" {
			kind = "sut"
		}
		e := &report.RunError{Kind: kind, Participant: spec.Name, Message: err.Error()}
		if rp != nil && rp.rep != nil {
			e.Command = ls.r.out.Command(rp.rep.Command) + "  (in " + ls.r.out.Abs(rp.rep.Dir) + ")"
		}
		if rp != nil && rp.proc != nil {
			e.SUTLog = rp.proc.Tail(30)
			rp.proc.Stop(3 * time.Second)
		}
		if rp != nil {
			cleanupDir(rp.freshDir)
		}
		if ctx.Err() != nil {
			return nil, false, false, e, ExitInterrupted
		}
		return nil, false, false, e, ExitSUT
	}
	if idx >= 0 {
		ls.r.participants[idx] = rp
	} else {
		ls.r.participants = append(ls.r.participants, rp)
	}
	if spec.Role == "sut" && (ls.r.sutPart == nil || ls.r.sutPart.spec.Name == spec.Name) {
		ls.r.sutPart = rp
		ls.logMu.Lock()
		ls.sutPartName = spec.Name
		ls.logMu.Unlock()
	}
	ls.attachParticipantLog(rp)
	ls.updateReportParticipant(rp.rep)
	return rp.rep, rp.rep.URL != oldURL, rp.rep.Dir != oldDir, nil, ExitPassed
}

// startParticipantPreservePort reuses prevPort when it is immediately bindable
// (so dependent services/proxies stay wired) without ever retrying a build,
// crash, or readiness failure twice.
func (ls *liveSession) startParticipantPreservePort(ctx context.Context, spec *config.Participant, prevPort int) (*runningParticipant, error) {
	if prevPort > 0 && spec.Port == 0 && spec.NeedPort && portBindable(ctx, prevPort) {
		clone := *spec
		clone.Port = prevPort
		rp, err := ls.r.startParticipant(ctx, &clone)
		if rp != nil {
			rp.spec = spec
		}
		return rp, err
	}
	return ls.r.startParticipant(ctx, spec)
}

func portBindable(ctx context.Context, port int) bool {
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	ln.Close()
	return true
}

func (ls *liveSession) reloadRunCapabilities(ctx context.Context) error {
	ls.r.caps.Close()
	ls.capsPrepared = false
	capLog := func(name, line string) {
		ls.recordLogLine("cap-"+name, line)
		ls.tl.add("capability_log", map[string]any{"capability": name, "line": line})
	}
	if err := ls.r.caps.PrepareRun(ls.r.runDir, ls.r.base, nil, capLog); err != nil {
		return err
	}
	ls.capsPrepared = true
	return ls.r.caps.BeforeScenario(ctx, ls.sc.info)
}

func (ls *liveSession) refreshProxies(ctx context.Context) error {
	oldPorts := make(map[string]int, len(ls.r.proxyOrder))
	for _, prx := range ls.r.proxyOrder {
		oldPorts[prx.Name] = prx.Port
		prx.Close() //nolint:contextcheck // Proxy shutdown uses its own short grace timeout.
	}
	ls.r.proxyOrder = nil
	clear(ls.r.proxies)
	for _, p := range ls.r.cfg.Proxies {
		v, err := ls.r.engine.EvalString(p.Target, ls.r.base)
		if err != nil {
			return fmt.Errorf("proxies.%s.target: %w", p.Name, err)
		}
		target, err := expr.Text(v)
		if err != nil {
			return fmt.Errorf("proxies.%s.target: %w", p.Name, err)
		}
		port := oldPorts[p.Name]
		inst, err := proxy.Start(ctx, p.Name, target, port)
		if err != nil && port != p.Port {
			inst, err = proxy.Start(ctx, p.Name, target, p.Port)
		}
		if err != nil {
			return err
		}
		inst.OnCall(func(c proxy.Call) { ls.tl.add("proxy_http", c) })
		ls.r.proxies[p.Name] = inst
		ls.r.proxyOrder = append(ls.r.proxyOrder, inst)
		ls.r.proxiesScope[p.Name] = map[string]any{
			"url":  inst.URL,
			"port": int64(inst.Port),
			"host": "127.0.0.1",
		}
	}
	return nil
}

// selectRestartTargets looks up specs from cfg.Participants so even if a prior
// restart failed, the participant can still be targeted and recovered.
func (ls *liveSession) selectRestartTargets(name string) []*config.Participant {
	var out []*config.Participant
	for _, sp := range ls.r.cfg.Participants {
		if name == "" && sp.Role == "sut" {
			out = append(out, sp)
		} else if name != "" && sp.Name == name {
			out = append(out, sp)
		}
	}
	return out
}

func (ls *liveSession) findParticipantIndex(name string) (int, *runningParticipant) {
	for i, rp := range ls.r.participants {
		if rp.spec.Name == name {
			return i, rp
		}
	}
	return -1, nil
}

func (ls *liveSession) updateReportParticipant(rep *report.Participant) {
	for i, existing := range ls.r.rep.Participants {
		if existing.Name == rep.Name {
			ls.r.rep.Participants[i] = rep
			return
		}
	}
	ls.r.rep.Participants = append(ls.r.rep.Participants, rep)
}

func (ls *liveSession) handleReset(w http.ResponseWriter, r *http.Request) {
	// Drain request body so net/http detects client disconnect while waiting on execMu.
	_, _ = io.Copy(io.Discard, r.Body)
	ls.execMu.Lock()
	ls.busy.Store(true)
	defer func() {
		ls.syncMetadata()
		ls.touch()
		ls.busy.Store(false)
		ls.execMu.Unlock()
	}()
	if r.Context().Err() != nil {
		writeJSONResponse(w, ResetResult{Error: r.Context().Err().Error(), ExitCode: ExitInterrupted})
		return
	}
	ls.resetSegmentState()
	if err := ls.r.caps.BeforeScenario(r.Context(), ls.sc.info); err != nil {
		writeJSONResponse(w, ResetResult{Error: err.Error(), ExitCode: ExitFailed})
		return
	}
	writeJSONResponse(w, ResetResult{UID: ls.sc.uid, TraceID: ls.sc.traceID, ExitCode: ExitPassed})
}

// handleLogs reads captured logs without blocking on execMu.
func (ls *liveSession) handleLogs(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	showAll := r.URL.Query().Get("all") == "true"
	tailN := 50
	if raw := r.URL.Query().Get("tail"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			tailN = n
		}
	}
	writeJSONResponse(w, ls.collectLogs(name, showAll, tailN))
}

func (ls *liveSession) collectLogs(name string, showAll bool, tailN int) LogsResult {
	ls.metaMu.RLock()
	parts := append([]*runningParticipant(nil), ls.metaParts...)
	caps := append([]CapabilityInfo(nil), ls.metaCaps...)
	ls.metaMu.RUnlock()

	if name != "" {
		for _, rp := range parts {
			if rp.spec.Name == name {
				return LogsResult{Sources: []LogSource{{Name: name, Path: filepath.Join(ls.r.runDir, rp.rep.Log), Lines: ls.tailLog(name, tailN)}}}
			}
		}
		for _, c := range caps {
			if c.Name == name || "cap-"+c.Name == name {
				key := "cap-" + c.Name
				return LogsResult{Sources: []LogSource{{Name: key, Path: filepath.Join(ls.r.runDir, key+".log"), Lines: ls.tailLog(key, tailN)}}}
			}
		}
		avail := make([]string, 0, len(parts)+len(caps))
		for _, rp := range parts {
			avail = append(avail, rp.spec.Name)
		}
		for _, c := range caps {
			avail = append(avail, c.Name)
		}
		return LogsResult{
			Error:    fmt.Sprintf("unknown log source %q (available: %s)", name, strings.Join(avail, ", ")),
			ExitCode: ExitConfig,
		}
	}

	var sources []LogSource
	if !showAll {
		for _, rp := range parts {
			if rp.spec.Role == "sut" {
				return LogsResult{Sources: []LogSource{{Name: rp.spec.Name, Path: filepath.Join(ls.r.runDir, rp.rep.Log), Lines: ls.tailLog(rp.spec.Name, tailN)}}}
			}
		}
	}
	for _, rp := range parts {
		sources = append(sources, LogSource{Name: rp.spec.Name, Path: filepath.Join(ls.r.runDir, rp.rep.Log), Lines: ls.tailLog(rp.spec.Name, tailN)})
	}
	for _, c := range caps {
		key := "cap-" + c.Name
		if lines := ls.tailLog(key, tailN); len(lines) > 0 {
			sources = append(sources, LogSource{Name: key, Path: filepath.Join(ls.r.runDir, key+".log"), Lines: lines})
		}
	}
	return LogsResult{Sources: sources}
}

func (ls *liveSession) tailLog(key string, tailN int) []string {
	if tailN == 0 {
		if root, err := os.OpenRoot(ls.r.runDir); err == nil {
			data, rerr := root.ReadFile(filepath.Base(key) + ".log")
			_ = root.Close()
			if rerr == nil {
				trimmed := strings.TrimRight(string(data), "\n")
				if trimmed == "" {
					return nil
				}
				return strings.Split(trimmed, "\n")
			}
		}
	}
	ls.logMu.Lock()
	defer ls.logMu.Unlock()
	lines := ls.partLogs[key]
	if tailN > 0 && len(lines) > tailN {
		lines = lines[len(lines)-tailN:]
	}
	return append([]string(nil), lines...)
}

func (ls *liveSession) handleHistory(w http.ResponseWriter, _ *http.Request) {
	ls.execMu.Lock()
	defer ls.execMu.Unlock()
	verified, observed := countHistory(ls.history)
	writeJSONResponse(w, HistoryResult{
		Entries:       append([]HistoryEntry(nil), ls.history...),
		VerifiedCount: verified,
		ObservedCount: observed,
	})
}

func (ls *liveSession) handleShutdown(w http.ResponseWriter, _ *http.Request) {
	writeJSONResponse(w, map[string]any{"ok": true})
	go ls.triggerShutdown()
}

func (ls *liveSession) checkSUTExited() (bool, string, []string) {
	running := map[string]*runningParticipant{}
	for _, rp := range ls.r.participants {
		running[rp.spec.Name] = rp
	}
	for _, sp := range ls.r.cfg.Participants {
		if sp.Role != "sut" {
			continue
		}
		rp := running[sp.Name]
		if rp == nil || rp.proc == nil {
			return true, fmt.Sprintf("participant %q is not running (run `rapide restart` or `rapide restart --all`)", sp.Name), ls.tailLog(sp.Name, 20)
		}
		if exited, code := rp.proc.Exited(); exited {
			return true, fmt.Sprintf("participant %q exited with code %d (run `rapide restart` or `rapide logs`)", rp.spec.Name, code), rp.proc.Tail(20)
		}
	}
	return false, "", nil
}

func (ls *liveSession) isConfigStale() bool {
	if ls.state == nil || ls.state.ConfigHash == "" || ls.state.Config == "" {
		return false
	}
	return configFingerprint(ls.state.Config) != ls.state.ConfigHash
}

func (ls *liveSession) beginSUTDelta() *[]string {
	buf := &[]string{}
	ls.logMu.Lock()
	ls.sutDelta = buf
	ls.logMu.Unlock()
	return buf
}

func (ls *liveSession) endSUTDelta(buf *[]string) []string {
	ls.logMu.Lock()
	if ls.sutDelta == buf {
		ls.sutDelta = nil
	}
	out := append([]string(nil), (*buf)...)
	ls.logMu.Unlock()
	return out
}

func (ls *liveSession) snapshotProxyCounts() map[string]int {
	counts := make(map[string]int, len(ls.r.proxyOrder))
	for _, prx := range ls.r.proxyOrder {
		counts[prx.Name] = len(prx.Calls())
	}
	return counts
}

func (ls *liveSession) diffProxyCalls(prev map[string]int) []proxy.Call {
	var diff []proxy.Call
	for _, prx := range ls.r.proxyOrder {
		calls := prx.Calls()
		start := prev[prx.Name]
		if start < len(calls) {
			diff = append(diff, calls[start:]...)
		}
	}
	return diff
}

func (ls *liveSession) absArtifacts(rels []string) []string {
	out := make([]string, len(rels))
	for i, rel := range rels {
		out[i] = filepath.Join(ls.r.runDir, rel)
	}
	return out
}

func (ls *liveSession) savedPreview(actionName string, params map[string]any) map[string]any {
	var keys []string
	if actionName == "set" {
		for k := range params {
			keys = append(keys, k)
		}
	} else if saveMap, ok := params["save"].(map[string]any); ok {
		for k := range saveMap {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	out := map[string]any{}
	for _, k := range keys {
		root := k
		if idx := strings.IndexAny(k, ".["); idx > 0 {
			root = k[:idx]
		}
		if v, ok := ls.sc.vars[root]; ok {
			out[root] = deepCloneValue(v)
		}
	}
	if red, ok := redactValueForOutput(out).(map[string]any); ok {
		return red
	}
	return out
}

func (ls *liveSession) snapshotParticipantStatuses(parts []*runningParticipant) []ParticipantStatus {
	out := make([]ParticipantStatus, 0, len(parts))
	for _, rp := range parts {
		exited, code := rp.proc.Exited()
		ps := ParticipantStatus{
			Name:    rp.spec.Name,
			Role:    rp.spec.Role,
			Command: rp.rep.Command,
			URL:     rp.rep.URL,
			Port:    rp.rep.Port,
			ReadyMS: rp.rep.ReadyMS,
			Log:     filepath.Join(ls.r.runDir, rp.rep.Log),
			Alive:   !exited,
		}
		if exited {
			c := code
			ps.ExitCode = &c
		}
		out = append(out, ps)
	}
	return out
}

func (ls *liveSession) proxyInfos() []ProxyInfo {
	out := make([]ProxyInfo, 0, len(ls.r.proxyOrder))
	for _, prx := range ls.r.proxyOrder {
		out = append(out, ProxyInfo{Name: prx.Name, Target: prx.Target, URL: prx.URL, Port: prx.Port})
	}
	return out
}

func (ls *liveSession) capabilityInfos() []CapabilityInfo {
	if ls.r.caps == nil {
		return nil
	}
	out := make([]CapabilityInfo, 0, len(ls.r.caps.Caps))
	for _, c := range ls.r.caps.Caps {
		names := make([]string, len(c.Manifest.Actions))
		for i, a := range c.Manifest.Actions {
			names[i] = a.Name
		}
		out = append(out, CapabilityInfo{Name: c.Config.Name, Lifecycle: c.Manifest.Lifecycle, Actions: names})
	}
	return out
}

func splitStepSentence(raw string) (keyword, clause, text string) {
	trimmed := strings.TrimSpace(raw)
	for _, pair := range []struct{ prefix, kw, cl string }{
		{"Given ", "Given ", "given"},
		{"When ", "When ", "when"},
		{"Then ", "Then ", "then"},
		{"And ", "And ", ""},
		{"But ", "But ", ""},
	} {
		if len(trimmed) > len(pair.prefix) && strings.EqualFold(trimmed[:len(pair.prefix)], pair.prefix) {
			return pair.kw, pair.cl, strings.TrimSpace(trimmed[len(pair.prefix):])
		}
	}
	return "", "", trimmed
}

func buildUndefinedStepError(kw, text string, err error) *report.RunError {
	pr := &report.Problem{Source: "cli", Text: kw + text}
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
	return &report.RunError{Kind: "undefined", Problems: []*report.Problem{pr}, Message: "1 step without a single definition"}
}

func collectConfigErr(problems *config.Errors, cfg *config.Config, err error) {
	if errs, ok := errors.AsType[config.Errors](err); ok {
		*problems = append(*problems, errs...)
	} else if err != nil {
		*problems = append(*problems, &config.Error{Source: cfg.Rel(cfg.Path), Msg: err.Error()})
	}
}

func makeConfigRunError(err error) *report.RunError {
	e := &report.RunError{Kind: "config", Message: err.Error()}
	if errs, ok := errors.AsType[config.Errors](err); ok {
		for _, ce := range errs {
			e.Problems = append(e.Problems, &report.Problem{Source: ce.Source, Message: ce.Msg})
		}
	}
	return e
}

func ensureOutGitignore(outBase string) {
	ignore := filepath.Join(outBase, ".gitignore")
	if _, err := os.Stat(ignore); errors.Is(err, os.ErrNotExist) {
		_ = os.WriteFile(ignore, []byte("# rapide run output\n*\n"), 0o644)
	}
}

func pruneOutPrefix(outBase, prefix, current string) {
	entries, err := os.ReadDir(outBase)
	if err != nil {
		return
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() && e.Name() != current && isGeneratedOutName(e.Name(), prefix) {
			dirs = append(dirs, e.Name())
		}
	}
	sort.Strings(dirs)
	for len(dirs) >= keepRuns {
		_ = os.RemoveAll(filepath.Join(outBase, dirs[0]))
		dirs = dirs[1:]
	}
}

// isGeneratedOutName matches `<prefix>YYYYMMDD-HHMMSS-xxxx` so user-created
// folders under a custom --out are never pruned.
func isGeneratedOutName(name, prefix string) bool {
	rest, ok := strings.CutPrefix(name, prefix)
	if !ok || len(rest) != 20 || rest[8] != '-' || rest[15] != '-' {
		return false
	}
	for _, idx := range []int{0, 1, 2, 3, 4, 5, 6, 7, 9, 10, 11, 12, 13, 14} {
		if rest[idx] < '0' || rest[idx] > '9' {
			return false
		}
	}
	for _, idx := range []int{16, 17, 18, 19} {
		c := rest[idx]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func randomToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func writeJSONResponse(w http.ResponseWriter, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(append(data, '\n'))
}

func countHistory(entries []HistoryEntry) (verified, observed int) {
	for _, e := range entries {
		switch e.Status {
		case "verified":
			verified++
		case "observed":
			observed++
		}
	}
	return verified, observed
}

func redactValueForOutput(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if k == "headers" || k == "request_headers" || k == "response_headers" {
				if hm, ok := val.(map[string]any); ok {
					out[k] = redactHeaderMap(hm)
					continue
				}
			}
			if actions.IsSensitiveHeader(k) || isSensitiveParamKey(k) {
				if s, isStr := val.(string); isStr {
					out[k] = actions.Redact(s)
					continue
				}
			}
			out[k] = redactValueForOutput(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = redactValueForOutput(item)
		}
		return out
	default:
		return v
	}
}

func deepCloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = deepCloneValue(v)
	}
	return out
}

func redactHeaderMap(hm map[string]any) map[string]any {
	red := make(map[string]any, len(hm))
	for hk, hv := range hm {
		if actions.IsSensitiveHeader(hk) {
			if s, isStr := hv.(string); isStr {
				red[hk] = actions.Redact(s)
				continue
			}
		}
		red[hk] = hv
	}
	return red
}
