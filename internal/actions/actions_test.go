package actions

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Carglass/rapide/internal/config"
	"github.com/Carglass/rapide/internal/match"
)

type stubScenario struct {
	lastObs    any
	lastEv     []EvidenceItem
	sanitizers []func([]match.Mismatch, any) []match.Mismatch
	aliases    map[string]any
	aliasEv    map[string][]EvidenceItem
}

func (s *stubScenario) Eval(raw any) (any, error)                       { return raw, nil }
func (s *stubScenario) EvalWith(raw any, _ map[string]any) (any, error) { return raw, nil }
func (s *stubScenario) Save(string, any) error                          { return nil }
func (s *stubScenario) LastObservation() (any, []EvidenceItem)          { return s.lastObs, s.lastEv }

func (s *stubScenario) ObservationByAlias(a string) (any, []EvidenceItem) {
	return s.aliases[a], s.aliasEv[a]
}

func (s *stubScenario) SetLastObservation(obs any, ev []EvidenceItem, alias string, sanitize func([]match.Mismatch, any) []match.Mismatch) {
	s.lastObs, s.lastEv = obs, ev
	if sanitize != nil {
		s.sanitizers = append(s.sanitizers, sanitize)
	}
	if alias != "" {
		if s.aliases == nil {
			s.aliases = map[string]any{}
			s.aliasEv = map[string][]EvidenceItem{}
		}
		s.aliases[alias], s.aliasEv[alias] = obs, ev
	}
}

func (s *stubScenario) SanitizeMismatches(ms []match.Mismatch, obs any) []match.Mismatch {
	out := ms
	for _, v := range slices.Backward(s.sanitizers) {
		out = v(out, obs)
	}
	return out
}
func (s *stubScenario) Record(string, any)                            {}
func (s *stubScenario) Attach(string, string, []byte) (string, error) { return "", nil }
func (s *stubScenario) RecordAssertion(AssertionRecord)               {}
func (s *stubScenario) AddGap(string)                                 {}
func (s *stubScenario) AddCoverage(string, string)                    {}
func (s *stubScenario) Context() RunContext                           { return RunContext{} }

func TestRunObserveWithinBoundedAttempts(t *testing.T) {
	t.Parallel()
	calls := 0
	reg := NewRegistry()
	_ = reg.Register(&Spec{
		Name:     "test.poll",
		Source:   "test",
		Observes: true,
		Observe: func(_ context.Context, _ Scenario, _ map[string]any) (*Result, error) {
			calls++
			return &Result{Observation: map[string]any{"status": "pending"}}, nil
		},
	})
	sc := &stubScenario{}
	err := reg.Run(context.Background(), sc, &config.Action{
		Name:   "test.poll",
		Params: map[string]any{"within": "180ms", "expect": map[string]any{"status": "done"}},
	})
	var f *ExpectationError
	if !errors.As(err, &f) || f.Kind != "assertion" {
		t.Fatalf("expected assertion failure, got %v", err)
	}
	if calls < 2 || calls > 8 {
		t.Fatalf("expected bounded retry count (2..8), got %d (busy-spin?)", calls)
	}
}

func TestRunObserveWithinPlusForDecoupled(t *testing.T) {
	t.Parallel()
	calls := 0
	reg := NewRegistry()
	_ = reg.Register(&Spec{
		Name:     "test.steady",
		Source:   "test",
		Observes: true,
		Observe: func(_ context.Context, _ Scenario, _ map[string]any) (*Result, error) {
			calls++
			return &Result{Observation: map[string]any{"v": int64(1)}}, nil
		},
	})
	sc := &stubScenario{}
	// for: (180ms) exceeds within: (80ms) — must hold the quiet window across
	// repeated observations once matched within 80ms.
	start := time.Now()
	err := reg.Run(context.Background(), sc, &config.Action{
		Name:   "test.steady",
		Params: map[string]any{"within": "80ms", "for": "180ms", "expect": map[string]any{"v": int64(1)}},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("within + longer for should pass on steady match, got %v", err)
	}
	if calls < 2 || elapsed < 150*time.Millisecond {
		t.Fatalf("quiet window was not actually held: calls=%d elapsed=%s", calls, elapsed)
	}
}

func TestRunObserveTransportErrorDoesNotReuseStaleMismatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		within  string
		quiet   string
		observe func(attempt int) (*Result, error)
	}{
		{
			name:   "mismatch then crash",
			within: "120ms",
			observe: func(attempt int) (*Result, error) {
				if attempt == 1 {
					return &Result{Observation: map[string]any{"v": int64(0)}}, nil
				}
				return nil, &ObserveError{Err: errors.New("connection refused")}
			},
		},
		{
			name:   "mismatch then match then quiet-window transport error",
			within: "150ms",
			quiet:  "120ms",
			observe: func(attempt int) (*Result, error) {
				switch attempt {
				case 1:
					return &Result{Observation: map[string]any{"v": int64(0)}}, nil
				case 2:
					return &Result{Observation: map[string]any{"v": int64(1)}}, nil
				default:
					return nil, &ObserveError{Err: errors.New("upstream vanished")}
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			attempt := 0
			reg := NewRegistry()
			_ = reg.Register(&Spec{
				Name:     "test.err",
				Source:   "test",
				Observes: true,
				Observe: func(_ context.Context, _ Scenario, _ map[string]any) (*Result, error) {
					attempt++
					return tc.observe(attempt)
				},
			})
			params := map[string]any{"within": tc.within, "expect": map[string]any{"v": int64(1)}}
			if tc.quiet != "" {
				params["for"] = tc.quiet
			}
			err := reg.Run(context.Background(), &stubScenario{}, &config.Action{Name: "test.err", Params: params})
			var f *ExpectationError
			if !errors.As(err, &f) {
				t.Fatalf("expected Failure, got %v", err)
			}
			if f.Kind != "error" {
				t.Fatalf("expected Kind=error (not stale assertion), got Kind=%q msg=%q mismatches=%v", f.Kind, f.Message, f.Mismatches)
			}
		})
	}
}

func TestHTTPHeaderMismatchRedactionAcrossActions(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	sc := &stubScenario{}
	secret := "session=long-private-token-example&part=2; HttpOnly"
	longSecret := "jwt=" + strings.Repeat("SECRET9876", 40) + "; HttpOnly"
	secondCookie := "auth=second-multi-header-secret-value; HttpOnly"
	// First HTTP response: health check with no secrets (verifies older sanitizers never clobber newer ones).
	healthObs := map[string]any{"status": int64(200), "headers": map[string]any{"content-type": "text/plain"}, "body": "ok", "text": "ok"}
	sc.SetLastObservation(healthObs, nil, "response", makeHTTPSanitizer(http.Header{"Content-Type": {"text/plain"}}))
	// Second HTTP response: login with >300-byte cookie + multiple Set-Cookie headers + Path/Domain attributes.
	loginHeader := http.Header{
		"Set-Cookie": {longSecret, "theme=dark; Path=/api/v1/orders; Domain=app.example.com", secondCookie},
	}
	loginObs := map[string]any{
		"status":  int64(200),
		"headers": map[string]any{"set-cookie": strings.Join(loginHeader["Set-Cookie"], ", ")},
		"body":    map[string]any{},
		"text":    "{}",
	}
	sc.SetLastObservation(loginObs, nil, "response", makeHTTPSanitizer(loginHeader))
	// Third HTTP call: real http.request carrying a request-side Bearer token.
	bearerToken := "eyJhbGciOiJIUzI1NiJ9.super-secret-jwt-payload.signature123"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Set-Cookie", secret)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	if err := reg.Run(context.Background(), sc, &config.Action{
		Name:   "http.request",
		Params: map[string]any{"method": "GET", "url": srv.URL, "bearer": bearerToken},
	}); err != nil {
		t.Fatalf("http.request failed: %v", err)
	}
	obs, _ := sc.ObservationByAlias("response")
	obsMap, ok := obs.(map[string]any)
	if !ok {
		t.Fatalf("observation is %T", obs)
	}

	cases := []struct {
		name   string
		action *config.Action
		forbid string
	}{
		{
			name:   "expect.response leaf header mismatch",
			action: &config.Action{Name: "expect.response", Params: map[string]any{"headers": map[string]any{"set-cookie": "wrong"}}},
			forbid: "private-token-example",
		},
		{
			name:   "expect.response echoing saved login cookie in expected body",
			action: &config.Action{Name: "expect.response", Params: map[string]any{"body": map[string]any{"session": secondCookie}}},
			forbid: "second-multi-header-secret-value",
		},
		{
			name:   "expect.last leaf header mismatch",
			action: &config.Action{Name: "expect.last", Params: map[string]any{"matches": map[string]any{"headers": map[string]any{"set-cookie": "wrong"}}}},
			forbid: "private-token-example",
		},
		{
			name:   "expect.value reading set-cookie header",
			action: &config.Action{Name: "expect.value", Params: map[string]any{"value": secret, "matches": "wrong"}},
			forbid: "private-token-example",
		},
		{
			name:   "expect.value reading bare cookie pair from second Set-Cookie header",
			action: &config.Action{Name: "expect.value", Params: map[string]any{"value": "auth=second-multi-header-secret-value", "matches": "wrong"}},
			forbid: "second-multi-header-secret-value",
		},
		{
			name:   "expect.value whole-map headers mismatch with JSON-escaped & after earlier response",
			action: &config.Action{Name: "expect.value", Params: map[string]any{"value": obsMap["headers"], "matches": "wrong"}},
			forbid: "private-token-example",
		},
		{
			name:   "expect.value reading saved >300-byte cookie from earlier response",
			action: &config.Action{Name: "expect.value", Params: map[string]any{"value": longSecret, "matches": "wrong"}},
			forbid: "SECRET9876SECRET9876",
		},
		{
			name: "expect.response whole headers map mismatch",
			action: &config.Action{
				Name: "expect.response",
				Params: map[string]any{"headers": &match.Matcher{
					Desc: "absent()",
					Fn:   func(_ any, present bool) (bool, string) { return !present, "key should be missing" },
				}},
			},
			forbid: "private-token-example",
		},
		{
			name:   "expect.value reading bare request Bearer token sent via http.request",
			action: &config.Action{Name: "expect.value", Params: map[string]any{"value": bearerToken, "matches": "wrong"}},
			forbid: "super-secret-jwt-payload",
		},
		{
			name:   "expect.value dynamic expected map key containing request Bearer token (Mismatch.Path)",
			action: &config.Action{Name: "expect.value", Params: map[string]any{"value": map[string]any{}, "matches": map[string]any{bearerToken: "v"}}},
			forbid: "super-secret-jwt-payload",
		},
		{
			name: "expect.value redacts secret in matcher Reason",
			action: &config.Action{
				Name: "expect.value",
				Params: map[string]any{
					"value": secondCookie,
					"matches": &match.Matcher{
						Desc: "check(...)",
						Fn:   func(v any, _ bool) (bool, string) { return false, "no such key: " + match.Format(v) },
					},
				},
			},
			forbid: "second-multi-header-secret-value",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := reg.Run(context.Background(), sc, tc.action)
			if err == nil {
				t.Fatal("expected mismatch failure")
			}
			if strings.Contains(err.Error(), tc.forbid) {
				t.Fatalf("raw secret leaked in mismatch: %s", err.Error())
			}
		})
	}

	// Set-Cookie attributes (Path, Domain) must NOT be registered as secrets or garble unrelated mismatches.
	err := reg.Run(context.Background(), sc, &config.Action{
		Name:   "expect.value",
		Params: map[string]any{"value": "https://app.example.com/api/v1/orders/42", "matches": "https://app.example.com/api/v1/orders/43"},
	})
	if err == nil || !strings.Contains(err.Error(), "https://app.example.com/api/v1/orders/42") {
		t.Fatalf("Set-Cookie Path/Domain attribute over-redacted unrelated URL: %v", err)
	}
}
