package e2e_test

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func rapideSession(t *testing.T, dir, outDir string, env []string, cmd string, args ...string) result {
	t.Helper()
	full := append([]string{cmd, "--out", outDir}, args...)
	c := exec.CommandContext(t.Context(), rapideBin, full...)
	c.Dir = dir
	c.Env = append(os.Environ(), env...)
	var outBuf, errBuf strings.Builder
	c.Stdout = &outBuf
	c.Stderr = &errBuf
	err := c.Run()
	code := 0
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatalf("running rapide %s: %v", cmd, err)
	}
	return result{code: code, stdout: outBuf.String(), stderr: errBuf.String(), outDir: outDir}
}

func cleanupSession(t *testing.T, dir, outDir string) {
	t.Helper()
	t.Cleanup(func() {
		c := exec.Command(rapideBin, "down", "--out", outDir) //nolint:noctx // Cleanup runs after t.Context() may be cancelled.
		c.Dir = dir
		_ = c.Run()
	})
}

func mustSessionPrefix(t *testing.T, r result, prefix string) {
	t.Helper()
	if r.code != 0 || !strings.HasPrefix(r.stdout, prefix) {
		t.Fatalf("expected exit 0 with prefix %q, got %d:\n%s%s", prefix, r.code, r.stdout, r.stderr)
	}
}

func TestSessionWorkflowAgainstFakesut(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(repoRoot, "fakesut")
	outDir := t.TempDir()
	cleanupSession(t, dir, outDir)

	// 1. Shift-left orientation before starting anything.
	stIdle := rapideSession(t, dir, outDir, nil, "status")
	if stIdle.code != 0 {
		t.Fatalf("status idle exit %d:\n%s%s", stIdle.code, stIdle.stdout, stIdle.stderr)
	}
	golden(t, "session-status-idle", stIdle)

	// 2. Start live session.
	up := rapideSession(t, dir, outDir, nil, "up", "--seed", "1")
	if up.code != 0 || !strings.Contains(up.stdout, "READY  live session active") {
		t.Fatalf("up exit %d:\n%s%s", up.code, up.stdout, up.stderr)
	}

	// 3. Status while live shows running participants, proxy, and capability actions.
	stLive := rapideSession(t, dir, outDir, nil, "status")
	for _, want := range []string{"session   running", "webhook_sink [service, alive]", "sut       [sut, alive]", "receipt (run): receipt.inspect"} {
		if stLive.code != 0 || !strings.Contains(stLive.stdout, want) {
			t.Errorf("expected %q in live status (exit %d):\n%s", want, stLive.code, stLive.stdout)
		}
	}

	// 4. Observe without asserting -> OBSERVED (never VERIFIED), saves variable.
	mustSessionPrefix(t, rapideSession(t, dir, outDir, nil, "do", "http.request",
		"method=POST", "path=/orders",
		"bearer={{ vars.token }}",
		`json={"customer":"Ada-{{ uid }}","sku":"book","qty":2}`,
		"--save", "order={{ response.body }}",
	), "OBSERVED  http.request")

	// 5. Verify with --expect and --within (same stone kernel polling loop).
	mustSessionPrefix(t, rapideSession(t, dir, outDir, nil, "do", "http.request",
		"path=/orders/{{ order.id }}",
		"bearer={{ vars.token }}",
		"--expect", `{"status":200,"body":{"status":"confirmed","total":2400}}`,
		"--within", "3s",
	), "VERIFIED  http.request")

	// 6. Project capability: observe first, then verify.
	mustSessionPrefix(t, rapideSession(t, dir, outDir, nil, "do", "receipt.inspect",
		"order_id={{ order.id }}", "token={{ vars.token }}",
	), "OBSERVED  receipt.inspect")
	mustSessionPrefix(t, rapideSession(t, dir, outDir, nil, "do", "receipt.inspect",
		"order_id={{ order.id }}", "token={{ vars.token }}",
		"--expect", `{"version":"v1","total":2400,"signature_valid":true}`,
	), "VERIFIED  receipt.inspect")

	// 7. Recording proxy observation and verification.
	mustSessionPrefix(t, rapideSession(t, dir, outDir, nil, "do", "proxy.calls",
		"proxy=webhook", "method=POST", "path=/events",
		"--expect", `{"count":1}`, "--within", "3s",
	), "VERIFIED  proxy.calls")

	// 8. Live logs include startup output.
	logs := rapideSession(t, dir, outDir, nil, "logs")
	if logs.code != 0 || !strings.Contains(logs.stdout, "fakesut: listening on 127.0.0.1:") {
		t.Fatalf("logs exit %d:\n%s", logs.code, logs.stdout)
	}

	// 9. Reuse project Gherkin steps in the same live session.
	mustSessionPrefix(t, rapideSession(t, dir, outDir, nil, "step", "Given I am signed in"), "OK  Given I am signed in")
	mustSessionPrefix(t, rapideSession(t, dir, outDir, nil, "step", `When "Grace" orders 1 "pen"`), "OBSERVED ")
	mustSessionPrefix(t, rapideSession(t, dir, outDir, nil, "step", `Then the order of "Grace" is pending with a total of 150`), "VERIFIED ")

	// 10. Restart SUT while keeping session alive, then verify health.
	rst := rapideSession(t, dir, outDir, nil, "restart")
	if rst.code != 0 || !strings.Contains(rst.stdout, "RESTARTED  1 participant") {
		t.Fatalf("restart exit %d:\n%s", rst.code, rst.stdout)
	}
	mustSessionPrefix(t, rapideSession(t, dir, outDir, nil, "do", "http.request", "path=/health", "--expect", `{"status":200,"body":{"ok":true}}`), "VERIFIED  http.request")

	// 11. Reset clears state & history without stopping SUT.
	mustSessionPrefix(t, rapideSession(t, dir, outDir, nil, "reset"), "RESET ")
	if p := rapideSession(t, dir, outDir, nil, "promote"); p.code != 1 {
		t.Fatalf("promote after reset should exit 1, got %d:\n%s", p.code, p.stdout)
	}

	// 12. Tear down cleanly.
	mustSessionPrefix(t, rapideSession(t, dir, outDir, nil, "down"), "STOPPED ")
	stAfter := rapideSession(t, dir, outDir, nil, "status")
	if !strings.Contains(stAfter.stdout, "session   not running") {
		t.Fatalf("expected session not running after down:\n%s", stAfter.stdout)
	}
}

func TestSessionCatchesFakesutBugWithGolden(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(repoRoot, "fakesut")
	outDir := t.TempDir()
	cleanupSession(t, dir, outDir)

	up := rapideSession(t, dir, outDir, []string{"FAKESUT_BUGS=bad-receipt"}, "up", "--seed", "1")
	if up.code != 0 {
		t.Fatalf("up exit %d:\n%s%s", up.code, up.stdout, up.stderr)
	}
	create := rapideSession(t, dir, outDir, nil, "do", "http.request",
		"method=POST", "path=/orders",
		"bearer={{ vars.token }}",
		`json={"customer":"Ada","sku":"book","qty":2}`,
		"--save", "order={{ response.body }}",
	)
	if create.code != 0 {
		t.Fatalf("create order exit %d:\n%s", create.code, create.stdout)
	}
	fail := rapideSession(t, dir, outDir, nil, "do", "receipt.inspect",
		"order_id={{ order.id }}", "token={{ vars.token }}",
		"--expect", `{"version":"v1","order_id":"{{ order.id }}","total":2400,"signature_valid":true}`,
	)
	if fail.code != 1 {
		t.Fatalf("expected exit 1 on bad-receipt, got %d:\n%s", fail.code, fail.stdout)
	}
	if !strings.Contains(fail.stdout, "$.signature_valid: expected true, got false") {
		t.Fatalf("expected exact $.signature_valid mismatch:\n%s", fail.stdout)
	}
	golden(t, "session-bug-bad-receipt", fail)
}

func TestSessionPromoteProducesRunnableRegressionScenario(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(repoRoot, "fakesut")
	outDir := t.TempDir()
	cleanupSession(t, dir, outDir)

	if r := rapideSession(t, dir, outDir, nil, "up", "--seed", "1"); r.code != 0 {
		t.Fatalf("up exit %d:\n%s", r.code, r.stdout)
	}

	// Unverified observation alone cannot be promoted.
	if r := rapideSession(t, dir, outDir, nil, "do", "http.request", "path=/health"); r.code != 0 {
		t.Fatalf("observe health exit %d:\n%s", r.code, r.stdout)
	}
	if r := rapideSession(t, dir, outDir, nil, "promote"); r.code != 1 || !strings.Contains(r.stdout, "0 verified expectations") {
		t.Fatalf("promote with 0 verified expectations should fail, got %d:\n%s", r.code, r.stdout)
	}

	// Reset and run a verified flow using project steps, then promote to a .feature file.
	if r := rapideSession(t, dir, outDir, nil, "reset"); r.code != 0 {
		t.Fatalf("reset exit %d:\n%s", r.code, r.stdout)
	}
	for _, sentence := range []string{
		`Given I am signed in`,
		`When "Ada" orders 2 "book"`,
		`Then the order of "Ada" is pending with a total of 2400`,
		`Then the signed receipt of "Ada" verifies for a total of 2400`,
	} {
		if r := rapideSession(t, dir, outDir, nil, "step", sentence); r.code != 0 {
			t.Fatalf("step %q exit %d:\n%s", sentence, r.code, r.stdout)
		}
	}
	promotedPath := filepath.Join(t.TempDir(), "promoted.feature")
	prom := rapideSession(t, dir, outDir, nil, "promote",
		"--feature", "Promoted orders",
		"--name", "Ada order and signed receipt",
		"--out-feature", promotedPath,
	)
	if prom.code != 0 {
		t.Fatalf("promote exit %d:\n%s", prom.code, prom.stdout)
	}
	if r := rapideSession(t, dir, outDir, nil, "down"); r.code != 0 {
		t.Fatalf("down exit %d:\n%s", r.code, r.stdout)
	}

	// The promoted scenario must pass both rapide check and rapide run.
	chk := rapide(t, nil, "check", promotedPath)
	if chk.code != 0 || !strings.HasPrefix(chk.stdout, "OK  1 scenario, 4 steps") {
		t.Fatalf("check promoted exit %d:\n%s", chk.code, chk.stdout)
	}
	runRes := rapide(t, nil, "run", promotedPath)
	if runRes.code != 0 {
		t.Fatalf("run promoted exit %d:\n%s", runRes.code, runRes.stdout)
	}
}

func TestSessionPromoteRawActionsGeneratesValidStepsYAML(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(repoRoot, "fakesut")
	outDir := t.TempDir()
	cleanupSession(t, dir, outDir)

	if r := rapideSession(t, dir, outDir, nil, "up", "--seed", "1"); r.code != 0 {
		t.Fatalf("up exit %d:\n%s", r.code, r.stdout)
	}
	mustSessionPrefix(t, rapideSession(t, dir, outDir, nil, "do", "http.request",
		"method=POST", "path=/orders",
		"bearer={{ vars.token }}",
		`json={"customer":"Ada","sku":"book","qty":2}`,
		"--save", "order={{ response.body }}",
	), "OBSERVED  http.request")
	mustSessionPrefix(t, rapideSession(t, dir, outDir, nil, "do", "receipt.inspect",
		"order_id={{ order.id }}", "token={{ vars.token }}",
		"--expect", `{"version":"v1","total":2400,"signature_valid":true}`,
	), "VERIFIED  receipt.inspect")

	tmp := t.TempDir()
	featPath := filepath.Join(tmp, "raw.feature")
	stepsPath := filepath.Join(tmp, "raw-steps.yaml")
	prom := rapideSession(t, dir, outDir, nil, "promote",
		"--name", "Raw action flow",
		"--out-feature", featPath,
		"--out-steps", stepsPath,
	)
	if prom.code != 0 {
		t.Fatalf("promote raw exit %d:\n%s", prom.code, prom.stdout)
	}
	featBytes, err := os.ReadFile(featPath)
	if err != nil {
		t.Fatal(err)
	}
	stepsBytes, err := os.ReadFile(stepsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(featBytes), "Then session step 2 verifies receipt.inspect") {
		t.Fatalf("unexpected promoted feature:\n%s", featBytes)
	}
	if !strings.Contains(string(stepsBytes), "then: session step 2 verifies receipt.inspect") {
		t.Fatalf("unexpected promoted steps YAML:\n%s", stepsBytes)
	}
}

func TestSessionEnforcesHardLineRules(t *testing.T) {
	t.Parallel()
	// 1. Vacuous Then step fails in live session (one-shot zero-participant mode).
	vacDir := filepath.Join(repoRoot, "e2e", "testdata", "vacuous")
	vac := rapideSession(t, vacDir, t.TempDir(), nil, "step", "Then the number is silently accepted")
	if vac.code != 1 || !strings.Contains(vac.stdout, "vacuous") {
		t.Fatalf("vacuous step should fail with exit 1:\n%s", vac.stdout)
	}

	// 2. Capability returning forbidden verdict key fails via rapide do.
	dir := t.TempDir()
	script := filepath.Join(dir, ".rapide", "badcap.sh")
	mustWrite(t, script, `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"manifest"'*)
      printf '{"jsonrpc":"2.0","id":1,"result":{"protocol_version":1,"name":"bad","lifecycle":"oneshot","actions":[{"name":"bad.judge","params":{}}]}}\n'
      ;;
    *'"method":"invoke"'*)
      printf '{"jsonrpc":"2.0","id":1,"result":{"passed":true,"observation":{"x":1}}}\n'
      ;;
    *'"method":"shutdown"'*)
      printf '{"jsonrpc":"2.0","id":2,"result":{}}\n'
      exit 0
      ;;
  esac
done
`)
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, ".rapide", "rapide.yaml"), `version: 0
capabilities:
  bad:
    command: [".rapide/badcap.sh"]
`)
	bad := rapideSession(t, dir, t.TempDir(), nil, "do", "bad.judge", "--expect", `{"x":1}`)
	if bad.code != 1 || !strings.Contains(bad.stdout, `forbidden key "passed"`) {
		t.Fatalf("expected forbidden key rejection, got %d:\n%s", bad.code, bad.stdout)
	}
}

func TestSessionUpWithCrashingSUT(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(repoRoot, "fakesut")
	outDir := t.TempDir()
	cleanupSession(t, dir, outDir)

	up := rapideSession(t, dir, outDir, []string{"FAKESUT_BUGS=crash"}, "up", "--seed", "1")
	if up.code != 3 {
		t.Fatalf("expected exit 3 for crashing SUT, got %d:\n%s%s", up.code, up.stdout, up.stderr)
	}
	if !strings.Contains(up.stdout, "SUT FAILED") || !strings.Contains(up.stdout, "crashing on purpose") {
		t.Fatalf("expected SUT FAILED with crash log:\n%s", up.stdout)
	}
	st := rapideSession(t, dir, outDir, nil, "status")
	if !strings.Contains(st.stdout, "session   not running") {
		t.Fatalf("expected no stale live session after crash:\n%s", st.stdout)
	}
}

func TestSessionDoWithoutUp(t *testing.T) {
	t.Parallel()
	// 1. Project with participants gives actionable hint to run rapide up.
	dir := filepath.Join(repoRoot, "fakesut")
	res := rapideSession(t, dir, t.TempDir(), nil, "do", "http.request", "path=/health")
	if res.code != 2 || !strings.Contains(res.stdout, "rapide up") {
		t.Fatalf("expected exit 2 with rapide up hint, got %d:\n%s", res.code, res.stdout)
	}

	// 2. Zero-participant capability project runs one-shot directly without rapide up.
	capDir := t.TempDir()
	script := filepath.Join(capDir, ".rapide", "cap.sh")
	mustWrite(t, script, `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"manifest"'*)
      printf '{"jsonrpc":"2.0","id":1,"result":{"protocol_version":1,"name":"calc","lifecycle":"oneshot","actions":[{"name":"calc.double","params":{"n":{"type":"int","required":true}},"returns":"{ result: int }"}]}}\n'
      ;;
    *'"method":"invoke"'*)
      n=$(printf '%s' "$line" | sed -n 's/.*"n":\([0-9]*\).*/\1/p')
      doubled=$((n * 2))
      printf '{"jsonrpc":"2.0","id":1,"result":{"observation":{"result":%d}}}\n' "$doubled"
      ;;
    *'"method":"shutdown"'*)
      printf '{"jsonrpc":"2.0","id":2,"result":{}}\n'
      exit 0
      ;;
  esac
done
`)
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(capDir, ".rapide", "rapide.yaml"), `version: 0
capabilities:
  calc:
    command: [".rapide/cap.sh"]
`)
	obs := rapideSession(t, capDir, t.TempDir(), nil, "do", "calc.double", "n=21", "--json")
	if obs.code != 0 {
		t.Fatalf("one-shot observe exit %d:\n%s", obs.code, obs.stdout)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(obs.stdout), &parsed); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, obs.stdout)
	}
	if parsed["status"] != "observed" {
		t.Fatalf("expected status observed, got %v", parsed["status"])
	}

	ver := rapideSession(t, capDir, t.TempDir(), nil, "do", "calc.double", "n=21", "--expect", `{"result":42}`)
	if ver.code != 0 || !strings.HasPrefix(ver.stdout, "VERIFIED  calc.double") {
		t.Fatalf("one-shot verify exit %d:\n%s", ver.code, ver.stdout)
	}

	fail := rapideSession(t, capDir, t.TempDir(), nil, "do", "calc.double", "n=21", "--expect", `{"result":99}`)
	if fail.code != 1 || !strings.Contains(fail.stdout, "$.result: expected 99, got 42") {
		t.Fatalf("one-shot verify fail exit %d:\n%s", fail.code, fail.stdout)
	}
}
