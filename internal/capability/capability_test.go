package capability

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestDecodeInvokeResultHardLine(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"passed", "pass", "ok", "failed", "verdict", "success"} {
		raw := json.RawMessage(`{"` + key + `":true,"observation":{"a":1}}`)
		_, err := decodeInvokeResult("demo", raw)
		if err == nil || !strings.Contains(err.Error(), "forbidden key") {
			t.Errorf("key %q: expected forbidden key error, got %v", key, err)
		}
	}

	_, err := decodeInvokeResult("demo", json.RawMessage(`{"bogus":1,"observation":{}}`))
	if err == nil || !strings.Contains(err.Error(), "unknown result key") {
		t.Errorf("expected unknown result key error, got %v", err)
	}

	_, err = decodeInvokeResult("demo", json.RawMessage(`{"observation":{},"artifacts":[{"name":"a.log","path":"/tmp/a.log"}]}`))
	if err == nil || !strings.Contains(err.Error(), `unknown key "path"`) {
		t.Errorf("expected unknown artifact key error, got %v", err)
	}

	_, err = decodeInvokeResult("demo", json.RawMessage(`{"observation":{},"gaps":"not a list"}`))
	if err == nil || !strings.Contains(err.Error(), "gaps must be a list") {
		t.Errorf("expected gaps type error, got %v", err)
	}
}

func TestDecodeInvokeResultFullEnvelope(t *testing.T) {
	t.Parallel()
	raw := json.RawMessage(`{
		"observation": {"count": 3, "valid": true},
		"events": [{"kind": "demo.did", "data": {"x": 1}}],
		"artifacts": [
			{"name": "raw.bin", "media_type": "application/octet-stream", "base64": "` + base64.StdEncoding.EncodeToString([]byte("hi")) + `"},
			{"name": "out.txt", "media_type": "text/plain", "text": "hello"}
		],
		"evidence": {"command": "pnpm lint", "exit_code": 0},
		"gaps": ["no coverage data"],
		"coverage": [{"surface": "cli", "id": "lint"}]
	}`)
	res, err := decodeInvokeResult("demo", raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	obs, ok := res.Observation.(map[string]any)
	if !ok {
		t.Fatalf("observation is %T", res.Observation)
	}
	if obs["count"] != int64(3) {
		t.Errorf("expected int64(3), got %#v", obs["count"])
	}
	if len(res.Events) != 1 || res.Events[0].Kind != "demo.did" {
		t.Errorf("unexpected events: %+v", res.Events)
	}
	if len(res.Artifacts) != 2 || string(res.Artifacts[0].Data) != "hi" || string(res.Artifacts[1].Data) != "hello" {
		t.Errorf("unexpected artifacts: %+v", res.Artifacts)
	}
	if len(res.Evidence) != 2 || res.Evidence[0].Label != "command" {
		t.Errorf("unexpected evidence: %+v", res.Evidence)
	}
	if len(res.Gaps) != 1 || res.Gaps[0] != "no coverage data" {
		t.Errorf("unexpected gaps: %+v", res.Gaps)
	}
	if len(res.Coverage) != 1 || res.Coverage[0].ID != "lint" {
		t.Errorf("unexpected coverage: %+v", res.Coverage)
	}
}

// A capability may exit before or after its request is written; either way the
// error is the same and its stderr is there to explain it.
func TestCallToExitedProcessKeepsStderr(t *testing.T) {
	t.Parallel()
	p, err := startRPC([]string{"sh", "-c", "echo 'missing package' >&2; exit 1"}, t.TempDir(), os.Environ(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close(time.Second)
	<-p.done
	_, err = p.call(t.Context(), "manifest", map[string]any{})
	if !errors.Is(err, io.EOF) {
		t.Errorf("error %v, want EOF", err)
	}
	if got := p.stderrSummary(); got != "missing package" {
		t.Errorf("stderr %q, want the reason the process gave", got)
	}
}
