// Package proxy implements a thin kernel-owned recording HTTP proxy.
//
// Putting a recording proxy in front of any project-local stateful mock or
// external dependency gives every scenario uniform wire evidence on
// timeline.jsonl, credential redaction, traceparent visibility, and
// observation queries (proxy.calls) without trusting mock authors to log.
package proxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Carglass/rapide/internal/actions"
	"github.com/Carglass/rapide/internal/match"
)

const bodyLimit = 64 << 10

// Call is one HTTP exchange captured by a recording proxy.
type Call struct {
	Proxy           string            `json:"proxy"`
	Method          string            `json:"method"`
	Path            string            `json:"path"`
	Query           string            `json:"query,omitempty"`
	RequestHeaders  map[string]string `json:"request_headers,omitempty"`
	RequestBody     string            `json:"request_body,omitempty"`
	RequestJSON     any               `json:"request_json,omitempty"`
	Status          int               `json:"status"`
	ResponseHeaders map[string]string `json:"response_headers,omitempty"`
	ResponseBody    string            `json:"response_body,omitempty"`
	Traceparent     string            `json:"traceparent,omitempty"`
	DurationMS      int64             `json:"duration_ms"`
	InFlight        bool              `json:"in_flight,omitempty"`
	Aborted         bool              `json:"aborted,omitempty"`
}

// ToMap converts a Call into a plain map for CEL expressions and matching.
func (c Call) ToMap() map[string]any {
	reqH := make(map[string]any, len(c.RequestHeaders))
	for k, v := range c.RequestHeaders {
		reqH[k] = v
	}
	respH := make(map[string]any, len(c.ResponseHeaders))
	for k, v := range c.ResponseHeaders {
		respH[k] = v
	}
	var body any = c.RequestBody
	if c.RequestJSON != nil {
		body = c.RequestJSON
	}
	return map[string]any{
		"proxy":            c.Proxy,
		"method":           c.Method,
		"path":             c.Path,
		"query":            c.Query,
		"headers":          reqH,
		"body":             body,
		"text":             c.RequestBody,
		"status":           int64(c.Status),
		"response_headers": respH,
		"response_body":    c.ResponseBody,
		"traceparent":      c.Traceparent,
		"duration_ms":      c.DurationMS,
		"in_flight":        c.InFlight,
		"aborted":          c.Aborted,
	}
}

type recordedCall struct {
	gen  uint64
	call Call
}

// Instance is one running recording proxy listener.
type Instance struct {
	Name   string
	Target string
	Port   int
	URL    string

	srv *http.Server

	mu     sync.Mutex
	gen    uint64 // incremented on Reset so late completions never leak into the next scenario
	calls  []*recordedCall
	onCall func(Call)
}

// Start opens a loopback listener that forwards to targetURL while recording
// every request and response.
func Start(ctx context.Context, name, targetURL string, port int) (*Instance, error) {
	u, err := url.Parse(targetURL)
	if err != nil {
		return nil, fmt.Errorf("proxy %q target %q: %w", name, targetURL, err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("proxy %q target %q must be a full http(s) URL", name, targetURL)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("proxy %q listen %s: %w", name, addr, err)
	}
	tcp, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		ln.Close()
		return nil, fmt.Errorf("proxy %q listens on a non-TCP address %s", name, ln.Addr())
	}
	actualPort := tcp.Port
	inst := &Instance{
		Name:   name,
		Target: targetURL,
		Port:   actualPort,
		URL:    fmt.Sprintf("http://127.0.0.1:%d", actualPort),
	}

	rp := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		// Forward what the caller sent. Rewrite drops forwarding headers and
		// malformed query parameters unless they are copied back.
		pr.Out.URL.RawQuery = pr.In.URL.RawQuery
		for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
			if v, ok := pr.In.Header[h]; ok {
				pr.Out.Header[h] = v
			}
		}
		pr.SetURL(u)
		pr.Out.Host = u.Host
	}}
	rp.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		http.Error(w, "rapide proxy upstream error: "+err.Error(), http.StatusBadGateway)
	}

	inst.srv = &http.Server{
		ReadHeaderTimeout: 30 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			inst.handle(rp, w, r)
		}),
	}
	go func() { _ = inst.srv.Serve(ln) }()
	return inst, nil
}

func (p *Instance) handle(rp *httputil.ReverseProxy, w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	// Record immediately on arrival (before reading the request body) so slow or
	// blocked uploads are visible during quiet windows and stay bound to the
	// scenario generation where they arrived.
	p.mu.Lock()
	entry := &recordedCall{
		gen: p.gen,
		call: Call{
			Proxy:          p.Name,
			Method:         r.Method,
			Path:           r.URL.Path,
			Query:          r.URL.RawQuery,
			RequestHeaders: flatten(r.Header, true),
			Traceparent:    r.Header.Get("Traceparent"),
			InFlight:       true,
		},
	}
	p.calls = append(p.calls, entry)
	cb := p.onCall
	p.mu.Unlock()

	rec := &responseRecorder{ResponseWriter: w, status: http.StatusOK}
	completed := false
	defer func() {
		p.mu.Lock()
		entry.call.Status = rec.status
		entry.call.ResponseHeaders = flatten(rec.Header(), true)
		entry.call.ResponseBody = truncate(rec.body.String())
		entry.call.DurationMS = time.Since(start).Milliseconds()
		entry.call.InFlight = false
		if !completed {
			entry.call.Aborted = true
		}
		finalSnap := entry.call
		p.mu.Unlock()
		if cb != nil {
			cb(finalSnap)
		}
	}()

	var reqBytes []byte
	if r.Body != nil {
		reqBytes, _ = io.ReadAll(r.Body)
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(reqBytes))
	}
	var reqJSON any
	trimmed := bytes.TrimSpace(reqBytes)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		if decoded, err := actions.DecodeJSON(trimmed); err == nil {
			reqJSON = decoded
		}
	}
	p.mu.Lock()
	entry.call.RequestBody = truncate(string(reqBytes))
	entry.call.RequestJSON = reqJSON
	p.mu.Unlock()

	rp.ServeHTTP(rec, r)
	completed = true
}

// OnCall installs a callback invoked whenever a request completes through the proxy.
func (p *Instance) OnCall(fn func(Call)) {
	p.mu.Lock()
	p.onCall = fn
	p.mu.Unlock()
}

// Reset clears recorded calls for a new scenario generation.
func (p *Instance) Reset() {
	p.mu.Lock()
	p.gen++
	p.calls = nil
	p.mu.Unlock()
}

// Calls returns a snapshot of recorded calls for the current scenario generation.
func (p *Instance) Calls() []Call {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Call, 0, len(p.calls))
	for _, rc := range p.calls {
		if rc.gen == p.gen {
			out = append(out, rc.call)
		}
	}
	return out
}

// Close shuts down the proxy listener.
func (p *Instance) Close() {
	if p.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = p.srv.Shutdown(ctx)
	}
}

// RegisterAction registers the built-in proxy.calls observation action bound to
// the run's live proxy instances. declaredNames (optional) enables upfront
// validation of literal proxy names during rapide check.
func RegisterAction(reg *actions.Registry, proxies map[string]*Instance, declaredNames ...string) {
	declared := map[string]bool{}
	for _, n := range declaredNames {
		declared[n] = true
	}
	_ = reg.Register(&actions.Spec{
		Name:        "proxy.calls",
		Source:      "core",
		Description: "Observe HTTP calls recorded by a kernel recording proxy during the current scenario",
		Observes:    true,
		Returns:     "{ count: int, calls: [{ method, path, query, headers, body, status, response_body, traceparent, duration_ms, in_flight, aborted }] }",
		Params: []actions.ParamSpec{
			{Name: "proxy", Type: "string", Required: true, Description: "Name of a proxy declared under proxies:"},
			{Name: "method", Type: "string", Description: "Optional HTTP method filter (e.g. POST)"},
			{Name: "path", Type: "string", Description: "Optional exact path filter (e.g. /charge)"},
			{Name: "trace", Type: "bool", Description: "When true, match only calls carrying this scenario's trace_id in traceparent"},
		},
		Validate: func(p map[string]any) error {
			if len(declared) == 0 {
				if name, ok := p["proxy"].(string); ok && !strings.Contains(name, "{{") {
					return fmt.Errorf("unknown proxy %q (no proxies declared under proxies:)", name)
				}
				return nil
			}
			if name, ok := p["proxy"].(string); ok && !strings.Contains(name, "{{") {
				if !declared[name] {
					return fmt.Errorf("unknown proxy %q (declared: %s)", name, strings.Join(declaredNames, ", "))
				}
			}
			return nil
		},
		Observe: func(_ context.Context, sc actions.Scenario, p map[string]any) (*actions.Result, error) {
			nameRaw, err := sc.Eval(p["proxy"])
			if err != nil {
				return nil, err
			}
			name := fmt.Sprint(nameRaw)
			inst, ok := proxies[name]
			if !ok {
				return nil, fmt.Errorf("proxy.calls: unknown proxy %q", name)
			}
			var methodFilter, pathFilter string
			if raw, ok := p["method"]; ok {
				v, err := sc.Eval(raw)
				if err != nil {
					return nil, err
				}
				methodFilter = strings.ToUpper(fmt.Sprint(v))
			}
			if raw, ok := p["path"]; ok {
				v, err := sc.Eval(raw)
				if err != nil {
					return nil, err
				}
				pathFilter = fmt.Sprint(v)
			}
			var traceOnly bool
			if raw, ok := p["trace"]; ok {
				v, err := sc.Eval(raw)
				if err != nil {
					return nil, err
				}
				b, ok := v.(bool)
				if !ok {
					return nil, fmt.Errorf("proxy.calls: trace must be a boolean, got %s", match.Format(v))
				}
				traceOnly = b
			}
			traceID := sc.Context().TraceID
			var matched []any
			for _, c := range inst.Calls() {
				if methodFilter != "" && strings.ToUpper(c.Method) != methodFilter {
					continue
				}
				if pathFilter != "" && c.Path != pathFilter {
					continue
				}
				if traceOnly && (traceID == "" || !strings.Contains(strings.ToLower(c.Traceparent), strings.ToLower(traceID))) {
					continue
				}
				matched = append(matched, c.ToMap())
			}
			if matched == nil {
				matched = []any{}
			}
			obs := map[string]any{
				"count": int64(len(matched)),
				"calls": matched,
			}
			return &actions.Result{
				Observation: obs,
				Evidence: []actions.EvidenceItem{
					{Label: "proxy", Value: fmt.Sprintf("%s (%d matching call(s))", name, len(matched))},
				},
			}, nil
		},
	})
}

type responseRecorder struct {
	http.ResponseWriter

	status int
	body   bytes.Buffer
}

func (r *responseRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *responseRecorder) Write(b []byte) (int, error) {
	if r.body.Len() < bodyLimit {
		rem := bodyLimit - r.body.Len()
		if len(b) < rem {
			r.body.Write(b)
		} else {
			r.body.Write(b[:rem])
		}
	}
	return r.ResponseWriter.Write(b)
}

// Flush forwards streaming flushes (SSE, chunked responses).
func (r *responseRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap exposes the underlying ResponseWriter for http.ResponseController.
func (r *responseRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func flatten(h http.Header, redact bool) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string]string, len(h))
	for k, v := range h {
		name := strings.ToLower(k)
		val := strings.Join(v, ", ")
		if redact && isSensitiveHeader(name) {
			val = actions.Redact(val)
		}
		out[name] = val
	}
	return out
}

func isSensitiveHeader(lowerName string) bool {
	switch lowerName {
	case "authorization", "proxy-authorization", "cookie", "set-cookie", "x-api-key", "api-key":
		return true
	}
	return false
}

func truncate(s string) string {
	if len(s) <= bodyLimit {
		return s
	}
	return match.Truncate(s, bodyLimit)
}
