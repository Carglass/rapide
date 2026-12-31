package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestProxyRecordsRedactsAndResets(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "sid=super-secret-session-cookie-value; HttpOnly")
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	p, err := Start("test", upstream.URL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	seenCh := make(chan Call, 4)
	p.OnCall(func(c Call) { seenCh <- c })

	req, _ := http.NewRequest(http.MethodPost, p.URL+"/events", strings.NewReader(`{"event":"paid"}`))
	req.Header.Set("Authorization", "Bearer super-secret-long-token-value")
	req.Header.Set("Traceparent", "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status %d, want 202", resp.StatusCode)
	}
	select {
	case <-seenCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for onCall callback")
	}

	calls := p.Calls()
	if len(calls) != 1 {
		t.Fatalf("calls=%d", len(calls))
	}
	if calls[0].Path != "/events" || calls[0].Traceparent == "" || calls[0].InFlight {
		t.Errorf("unexpected call: %+v", calls[0])
	}
	if auth := calls[0].RequestHeaders["authorization"]; strings.Contains(auth, "token-value") {
		t.Errorf("authorization header was not redacted: %q", auth)
	}
	if sc := calls[0].ResponseHeaders["set-cookie"]; strings.Contains(sc, "session-cookie-value") {
		t.Errorf("set-cookie header was not redacted: %q", sc)
	}
	if m, ok := calls[0].RequestJSON.(map[string]any); !ok || m["event"] != "paid" {
		t.Errorf("expected decoded JSON body, got %#v", calls[0].RequestJSON)
	}

	p.Reset()
	if len(p.Calls()) != 0 {
		t.Errorf("expected 0 calls after reset")
	}
}

func TestProxyRecordsInFlightCallsImmediately(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	p, err := Start("slow", upstream.URL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	// Register unblock AFTER server-close defers so LIFO execution unblocks the
	// handler before upstream.Close() / p.Close() wait for in-flight requests.
	defer unblock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := http.Get(p.URL + "/slow")
		if err == nil {
			resp.Body.Close()
		}
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for upstream handler")
	}
	calls := p.Calls()
	if len(calls) != 1 || !calls[0].InFlight {
		t.Fatalf("expected 1 in-flight call immediately on arrival, got %+v", calls)
	}
	// Resetting before completion must prevent the late response from appearing in the new generation.
	p.Reset()
	unblock()
	<-done
	if got := p.Calls(); len(got) != 0 {
		t.Fatalf("late completion leaked into new generation: %+v", got)
	}
}
