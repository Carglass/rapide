package runner_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Carglass/rapide/internal/runner"
)

func TestOneShotStepValidatesActionsBeforeRunning(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, ".rapide", "rapide.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`version: 0
steps:
  - then: broken step
    do:
      - expect.value: {}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	code := runner.Step(t.Context(), runner.StepOptions{
		ConfigPath: cfgPath,
		OutDir:     t.TempDir(),
		Sentence:   "Then broken step",
		Version:    "test",
		Stdout:     &out,
	})
	if code != runner.ExitConfig {
		t.Fatalf("expected ExitConfig (%d) for invalid expect.value:{}, got %d:\n%s", runner.ExitConfig, code, out.String())
	}
	if strings.Contains(out.String(), "VERIFIED") {
		t.Fatalf("must never report VERIFIED for invalid action:\n%s", out.String())
	}
}

func TestOneShotStepVacuityWithoutKeyword(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, ".rapide", "rapide.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`version: 0
steps:
  - then: silently ignored
    do:
      - set: { x: 1 }
`), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	code := runner.Step(t.Context(), runner.StepOptions{
		ConfigPath: cfgPath,
		OutDir:     t.TempDir(),
		Sentence:   "silently ignored",
		Version:    "test",
		Stdout:     &out,
	})
	if code != runner.ExitFailed || !strings.Contains(out.String(), "vacuous") {
		t.Fatalf("omitting Then must still fail as vacuous, got %d:\n%s", code, out.String())
	}
}

func TestLiveSessionRaceAndSemantics(t *testing.T) {
	t.Parallel()
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	pollHit := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/poll":
			select {
			case pollHit <- struct{}{}:
			default:
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/slow":
			close(slowStarted)
			select {
			case <-releaseSlow:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ready":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	outDir := t.TempDir()
	cfgPath := filepath.Join(dir, ".rapide", "rapide.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := `version: 0
participants:
  chatty:
    command: ["/bin/sh", "-c", "i=0; while true; do i=$((i+1)); echo line-$i; sleep 0.05; done"]
    ready:
      none: true
`
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	readyFile := filepath.Join(outDir, "ready.json")
	ctx, cancel := context.WithCancel(t.Context())
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- runner.ServeSession(ctx, runner.ServeOptions{
			ConfigPath:  cfgPath,
			OutDir:      outDir,
			Seed:        1,
			IdleTimeout: 0,
			ReadyFile:   readyFile,
			Version:     "test",
		})
	}()
	t.Cleanup(func() {
		var downOut bytes.Buffer
		_ = runner.Down(context.Background(), runner.DownOptions{ConfigPath: cfgPath, OutDir: outDir, Stdout: &downOut})
		cancel()
		<-doneCh
	})

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// 1. Barrier-synchronized proof: /slow cannot return until Status and Logs both finish.
	var wg sync.WaitGroup
	wg.Go(func() {
		var buf bytes.Buffer
		code := runner.Do(t.Context(), runner.DoOptions{
			ConfigPath: cfgPath,
			OutDir:     outDir,
			Action:     "http.request",
			KVArgs:     []string{"url=" + srv.URL + "/slow"},
			ExpectRaw:  `{status: 200, body: {ready: true}}`,
			Version:    "test",
			Stdout:     &buf,
		})
		if code != 0 {
			t.Errorf("slow do failed (%d): %s", code, buf.String())
		}
	})
	<-slowStarted
	var sbuf, lbuf bytes.Buffer
	if code := runner.Status(t.Context(), runner.StatusOptions{ConfigPath: cfgPath, OutDir: outDir, Version: "test", Stdout: &sbuf}); code != 0 {
		t.Fatalf("concurrent status failed (%d): %s", code, sbuf.String())
	}
	if !strings.Contains(sbuf.String(), "session   running") {
		t.Fatalf("concurrent status lost session:\n%s", sbuf.String())
	}
	if code := runner.Logs(t.Context(), runner.LogsOptions{ConfigPath: cfgPath, OutDir: outDir, Name: "chatty", Tail: 5, Stdout: &lbuf}); code != 0 {
		t.Fatalf("concurrent logs failed (%d): %s", code, lbuf.String())
	}
	close(releaseSlow)
	wg.Wait()

	// 2. Empty expect {} and empty expect.response are both rejected by shared validation.
	var emptyRespOut, emptyExpectOut bytes.Buffer
	if code := runner.Do(t.Context(), runner.DoOptions{
		ConfigPath: cfgPath, OutDir: outDir, Action: "expect.response", Version: "test", Stdout: &emptyRespOut,
	}); code != runner.ExitConfig {
		t.Fatalf("empty expect.response should fail with ExitConfig, got %d:\n%s", code, emptyRespOut.String())
	}
	if code := runner.Do(t.Context(), runner.DoOptions{
		ConfigPath: cfgPath, OutDir: outDir, Action: "http.request",
		KVArgs: []string{"url=" + srv.URL + "/health"}, ExpectRaw: `{}`, Version: "test", Stdout: &emptyExpectOut,
	}); code != runner.ExitConfig {
		t.Fatalf("empty expect {} should fail with ExitConfig, got %d:\n%s", code, emptyExpectOut.String())
	}

	// 3. Restart must start a fresh segment (clearing observations, vars, and history).
	var rstOut bytes.Buffer
	if code := runner.Restart(t.Context(), runner.RestartOptions{ConfigPath: cfgPath, OutDir: outDir, Name: "chatty", Stdout: &rstOut}); code != 0 {
		t.Fatalf("restart chatty failed (%d): %s", code, rstOut.String())
	}
	var staleOut bytes.Buffer
	if code := runner.Do(t.Context(), runner.DoOptions{
		ConfigPath: cfgPath, OutDir: outDir, Action: "expect.response", KVArgs: []string{"status=200"}, Version: "test", Stdout: &staleOut,
	}); code == 0 {
		t.Fatalf("expect.response after restart must not verify stale response:\n%s", staleOut.String())
	}

	// 4. Down from a different project sharing --out must refuse (ExitConfig) and keep this session alive.
	otherDir := t.TempDir()
	otherCfg := filepath.Join(otherDir, ".rapide", "rapide.yaml")
	if err := os.MkdirAll(filepath.Dir(otherCfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherCfg, []byte("version: 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var wrongDown bytes.Buffer
	if code := runner.Down(t.Context(), runner.DownOptions{ConfigPath: otherCfg, OutDir: outDir, Stdout: &wrongDown}); code != runner.ExitConfig {
		t.Fatalf("down from different project must refuse with ExitConfig, got %d:\n%s", code, wrongDown.String())
	}

	// 5. Reset under continuous logging must not race.
	var resetOut bytes.Buffer
	if code := runner.Reset(t.Context(), runner.ResetOptions{ConfigPath: cfgPath, OutDir: outDir, Stdout: &resetOut}); code != 0 {
		t.Fatalf("reset failed (%d): %s", code, resetOut.String())
	}

	// 6. Promote redacts literal secrets and pre-checks both files before writing.
	assertPromoteRedactsAndNoClobber(t, cfgPath, outDir, srv.URL)

	// 7. Down cancels an active in-flight --within action cleanly instead of hanging.
	assertDownCancelsInFlight(t, cfgPath, outDir, srv.URL, pollHit)
}

func assertPromoteRedactsAndNoClobber(t *testing.T, cfgPath, outDir, srvURL string) {
	t.Helper()
	var authOut bytes.Buffer
	if code := runner.Do(t.Context(), runner.DoOptions{
		ConfigPath: cfgPath, OutDir: outDir, Action: "http.request",
		KVArgs: []string{"url=" + srvURL + "/health", "bearer=TOPSECRET_LITERAL_TOKEN"}, ExpectRaw: `{"status":200}`, Version: "test", Stdout: &authOut,
	}); code != 0 {
		t.Fatalf("authed do failed (%d): %s", code, authOut.String())
	}
	promDir := t.TempDir()
	featFile := filepath.Join(promDir, "p.feature")
	stepsFile := filepath.Join(promDir, "p.yaml")
	if err := os.WriteFile(stepsFile, []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	var halfOut bytes.Buffer
	if code := runner.Promote(t.Context(), runner.PromoteOptions{
		ConfigPath: cfgPath, OutDir: outDir, Name: "Redacted flow", OutFeature: featFile, OutSteps: stepsFile, Stdout: &halfOut,
	}); code != runner.ExitConfig {
		t.Fatalf("promote must refuse clobbering existing steps file, got %d:\n%s", code, halfOut.String())
	}
	if _, err := os.Stat(featFile); err == nil {
		t.Fatalf("promote left half-written feature file after steps clobber failure")
	}
	freshSteps := filepath.Join(promDir, "fresh.yaml")
	var promOut bytes.Buffer
	if code := runner.Promote(t.Context(), runner.PromoteOptions{
		ConfigPath: cfgPath, OutDir: outDir, Name: "Redacted flow", OutFeature: featFile, OutSteps: freshSteps, Stdout: &promOut,
	}); code != 0 {
		t.Fatalf("promote failed (%d): %s", code, promOut.String())
	}
	stepsBytes, err := os.ReadFile(freshSteps)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stepsBytes), "TOPSECRET_LITERAL_TOKEN") {
		t.Fatalf("promote leaked literal bearer token into YAML:\n%s", stepsBytes)
	}
}

func assertDownCancelsInFlight(t *testing.T, cfgPath, outDir, srvURL string, pollHit <-chan struct{}) {
	t.Helper()
	var blockedWG sync.WaitGroup
	var pollCode int
	blockedWG.Go(func() {
		var b bytes.Buffer
		pollCode = runner.Do(t.Context(), runner.DoOptions{
			ConfigPath: cfgPath, OutDir: outDir, Action: "http.request",
			KVArgs: []string{"url=" + srvURL + "/poll"}, ExpectRaw: `{"status":999}`, Within: "30s", Version: "test", Stdout: &b,
		})
	})
	<-pollHit
	downStart := time.Now()
	var downOut bytes.Buffer
	if code := runner.Down(t.Context(), runner.DownOptions{ConfigPath: cfgPath, OutDir: outDir, Stdout: &downOut}); code != 0 {
		t.Fatalf("down during active --within failed (%d): %s", code, downOut.String())
	}
	if elapsed := time.Since(downStart); elapsed > 4*time.Second {
		t.Fatalf("down took %s (expected immediate cancellation of in-flight --within)", elapsed)
	}
	blockedWG.Wait()
	if pollCode == 0 {
		t.Fatalf("cancelled --within poll must not succeed")
	}
}
