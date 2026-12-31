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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/slow":
			time.Sleep(350 * time.Millisecond)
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
	// Declare a chatty participant so log callbacks fire concurrently with reset/status/shutdown.
	cfgYAML := `version: 0
participants:
  chatty:
    command: ["/bin/sh", "-c", "i=0; while true; do i=$((i+1)); echo line-$i; sleep 0.05; done"]
    ready:
      none: true
steps:
  - then: vacuous check
    do:
      - set: { x: 1 }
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

	// Wait until session is ready.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// 1. Run a slow /do while polling Status and Logs concurrently (must not block, race, or delete session.json).
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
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
	}()
	go func() {
		defer wg.Done()
		time.Sleep(80 * time.Millisecond)
		var sbuf, lbuf bytes.Buffer
		if code := runner.Status(t.Context(), runner.StatusOptions{ConfigPath: cfgPath, OutDir: outDir, Version: "test", Stdout: &sbuf}); code != 0 {
			t.Errorf("concurrent status failed (%d): %s", code, sbuf.String())
		}
		if !strings.Contains(sbuf.String(), "session   running") {
			t.Errorf("concurrent status lost session:\n%s", sbuf.String())
		}
		if code := runner.Logs(t.Context(), runner.LogsOptions{ConfigPath: cfgPath, OutDir: outDir, Name: "chatty", Tail: 5, Stdout: &lbuf}); code != 0 {
			t.Errorf("concurrent logs failed (%d): %s", code, lbuf.String())
		}
	}()
	wg.Wait()

	// 2. Empty expect {} and empty expect.response must be rejected.
	var emptyOut bytes.Buffer
	if code := runner.Do(t.Context(), runner.DoOptions{
		ConfigPath: cfgPath,
		OutDir:     outDir,
		Action:     "expect.response",
		Version:    "test",
		Stdout:     &emptyOut,
	}); code != runner.ExitConfig {
		t.Fatalf("empty expect.response should fail with ExitConfig, got %d:\n%s", code, emptyOut.String())
	}

	// 3. Restart must clear prior observation so expect.response cannot falsely verify old response.
	var rstOut bytes.Buffer
	if code := runner.Restart(t.Context(), runner.RestartOptions{ConfigPath: cfgPath, OutDir: outDir, Name: "chatty", Stdout: &rstOut}); code != 0 {
		t.Fatalf("restart chatty failed (%d): %s", code, rstOut.String())
	}
	var staleOut bytes.Buffer
	if code := runner.Do(t.Context(), runner.DoOptions{
		ConfigPath: cfgPath,
		OutDir:     outDir,
		Action:     "expect.response",
		KVArgs:     []string{"status=200"},
		Version:    "test",
		Stdout:     &staleOut,
	}); code == 0 {
		t.Fatalf("expect.response after restart must not verify stale response:\n%s", staleOut.String())
	}

	// 4. Reset under continuous logging must not race.
	var resetOut bytes.Buffer
	if code := runner.Reset(t.Context(), runner.ResetOptions{ConfigPath: cfgPath, OutDir: outDir, Stdout: &resetOut}); code != 0 {
		t.Fatalf("reset failed (%d): %s", code, resetOut.String())
	}

	// 5. Promote redacts literal bearer tokens and refuses overwriting existing files without --force.
	var authOut bytes.Buffer
	if code := runner.Do(t.Context(), runner.DoOptions{
		ConfigPath: cfgPath,
		OutDir:     outDir,
		Action:     "http.request",
		KVArgs:     []string{"url=" + srv.URL + "/health", "bearer=TOPSECRET_LITERAL_TOKEN"},
		ExpectRaw:  `{"status":200}`,
		Version:    "test",
		Stdout:     &authOut,
	}); code != 0 {
		t.Fatalf("authed do failed (%d): %s", code, authOut.String())
	}
	featFile := filepath.Join(t.TempDir(), "p.feature")
	stepsFile := filepath.Join(t.TempDir(), "p.yaml")
	var promOut bytes.Buffer
	if code := runner.Promote(t.Context(), runner.PromoteOptions{
		ConfigPath: cfgPath,
		OutDir:     outDir,
		Name:       "Redacted flow",
		OutFeature: featFile,
		OutSteps:   stepsFile,
		Stdout:     &promOut,
	}); code != 0 {
		t.Fatalf("promote failed (%d): %s", code, promOut.String())
	}
	stepsBytes, err := os.ReadFile(stepsFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stepsBytes), "TOPSECRET_LITERAL_TOKEN") {
		t.Fatalf("promote leaked literal bearer token into YAML:\n%s", stepsBytes)
	}
	var clobberOut bytes.Buffer
	if code := runner.Promote(t.Context(), runner.PromoteOptions{
		ConfigPath: cfgPath,
		OutDir:     outDir,
		Name:       "Redacted flow",
		OutFeature: featFile,
		OutSteps:   stepsFile,
		Stdout:     &clobberOut,
	}); code != runner.ExitConfig {
		t.Fatalf("promote without --force must refuse overwriting existing file, got %d:\n%s", code, clobberOut.String())
	}

	// 6. Unknown log source returns ExitConfig.
	var unkLog bytes.Buffer
	if code := runner.Logs(t.Context(), runner.LogsOptions{ConfigPath: cfgPath, OutDir: outDir, Name: "nonexistent", Stdout: &unkLog}); code != runner.ExitConfig {
		t.Fatalf("unknown log source should exit %d, got %d:\n%s", runner.ExitConfig, code, unkLog.String())
	}

	// 7. Clean shutdown via Down.
	var downOut bytes.Buffer
	if code := runner.Down(t.Context(), runner.DownOptions{ConfigPath: cfgPath, OutDir: outDir, Stdout: &downOut}); code != 0 {
		t.Fatalf("down failed (%d): %s", code, downOut.String())
	}
}
