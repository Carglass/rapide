package actions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/match"
)

// Response is an HTTP response as expressions see it.
type Response struct {
	Status   int64
	Headers  map[string]any // lower-case names
	Body     any            // decoded JSON, or the text
	Text     string
	Exchange *Exchange
}

// Value is the response as the response variable exposes it.
func (r *Response) Value() map[string]any {
	return map[string]any{"status": r.Status, "headers": r.Headers, "body": r.Body, "text": r.Text}
}

// Exchange is one HTTP request and its response, kept as evidence.
type Exchange struct {
	Method          string            `json:"method"`
	URL             string            `json:"url"`
	RequestHeaders  map[string]string `json:"request_headers,omitempty"`
	RequestBody     string            `json:"request_body,omitempty"`
	Status          int               `json:"status,omitempty"`
	ResponseHeaders map[string]string `json:"response_headers,omitempty"`
	ResponseBody    string            `json:"response_body,omitempty"`
	DurationMS      int64             `json:"duration_ms"`
	Error           string            `json:"error,omitempty"`
}

// evidenceLimit caps the bodies kept in the timeline.
const evidenceLimit = 64 << 10

var client = &http.Client{
	// The system under test is observed as it answers: redirects are not followed.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

var expectKeys = []string{"status", "headers", "body"}

func init() {
	register(&Spec{
		Name: "http.request",
		Keys: []string{"method", "path", "url", "query", "headers", "bearer", "json", "body", "timeout", "expect", "within", "save"},
		Validate: func(p map[string]any) error {
			_, hasPath := p["path"]
			_, hasURL := p["url"]
			if hasPath == hasURL {
				return fmt.Errorf("give exactly one of path (on the SUT) or url")
			}
			if path, ok := p["path"].(string); ok && !strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "{{") {
				return fmt.Errorf("path must start with /")
			}
			_, hasJSON := p["json"]
			_, hasBody := p["body"]
			if hasJSON && hasBody {
				return fmt.Errorf("give json or body, not both")
			}
			if _, ok := p["within"]; ok {
				if _, ok := p["expect"]; !ok {
					return fmt.Errorf("within repeats the request until expect passes, so it needs expect")
				}
			}
			if err := literalDuration("within", p["within"]); err != nil {
				return err
			}
			if err := literalDuration("timeout", p["timeout"]); err != nil {
				return err
			}
			if err := validateExpect(p["expect"]); err != nil {
				return fmt.Errorf("expect: %w", err)
			}
			if s, ok := p["save"]; ok {
				if _, ok := s.(map[string]any); !ok {
					return fmt.Errorf("save maps variable names to values, e.g. save: { order: \"{{ response.body }}\" }")
				}
			}
			return nil
		},
		Run: httpRequest,
	})
	register(&Spec{
		Name:     "expect.response",
		Keys:     expectKeys,
		Validate: func(p map[string]any) error { return validateExpect(p) },
		Run: func(_ context.Context, sc Scenario, p map[string]any) error {
			resp := sc.Response()
			if resp == nil {
				return fmt.Errorf("there is no response to check yet: expect.response checks the last http.request")
			}
			expected, err := sc.Eval(map[string]any(p))
			if err != nil {
				return err
			}
			if ms := compareResponse(expected, resp); len(ms) > 0 {
				return &Failure{Message: "response did not match", Mismatches: ms, Exchange: resp.Exchange}
			}
			return nil
		},
	})
}

func validateExpect(raw any) error {
	if raw == nil {
		return nil
	}
	if s, ok := raw.(string); ok && expr.HasTemplate(s) {
		return nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("expected a map with status, headers and/or body")
	}
	for k := range m {
		if !contains(expectKeys, k) {
			return fmt.Errorf("unknown key %q (expected status, headers or body)", k)
		}
	}
	return nil
}

func httpRequest(ctx context.Context, sc Scenario, p map[string]any) error {
	req, err := buildRequest(sc, p)
	if err != nil {
		return err
	}
	timeout, err := duration(sc, p["timeout"], 10*time.Second)
	if err != nil {
		return fmt.Errorf("timeout: %w", err)
	}
	within, err := duration(sc, p["within"], 0)
	if err != nil {
		return fmt.Errorf("within: %w", err)
	}
	expectRaw, hasExpect := p["expect"]

	deadline := time.Now().Add(within)
	interval := 50 * time.Millisecond
	for attempt := 1; ; attempt++ {
		resp, ex, sendErr := send(ctx, req, timeout)
		sc.Record("http", ex)
		var mismatches []match.Mismatch
		if sendErr == nil {
			sc.SetResponse(resp)
			if hasExpect {
				expected, err := sc.Eval(expectRaw)
				if err != nil {
					return err
				}
				mismatches = compareResponse(expected, resp)
			}
			if len(mismatches) == 0 {
				if save, ok := p["save"].(map[string]any); ok {
					return saveAll(sc, save)
				}
				return nil
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if within > 0 && time.Now().Before(deadline) {
			// Keep trying until the deadline, with a last attempt right at it.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(min(interval, time.Until(deadline))):
			}
			interval = min(interval*3/2, 500*time.Millisecond)
			continue
		}
		msg := "response did not match"
		if sendErr != nil {
			msg = fmt.Sprintf("%s %s failed: %v", ex.Method, ex.URL, sendErr)
		}
		if within > 0 {
			msg = fmt.Sprintf("%s, still after %s (%d attempts)", msg, within, attempt)
		}
		return &Failure{Message: msg, Mismatches: mismatches, Exchange: ex}
	}
}

type request struct {
	method  string
	url     string
	headers http.Header
	body    []byte
}

func buildRequest(sc Scenario, p map[string]any) (*request, error) {
	r := &request{method: "GET", headers: http.Header{}}
	if raw, ok := p["method"]; ok {
		v, err := evalString(sc, raw, "method")
		if err != nil {
			return nil, err
		}
		r.method = strings.ToUpper(v)
	}
	if raw, ok := p["path"]; ok {
		path, err := evalString(sc, raw, "path")
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(path, "/") {
			return nil, fmt.Errorf("path must start with /, got %q", path)
		}
		r.url = strings.TrimSuffix(sc.SUTURL(), "/") + path
	} else {
		u, err := evalString(sc, p["url"], "url")
		if err != nil {
			return nil, err
		}
		r.url = u
	}
	if raw, ok := p["query"]; ok {
		v, err := sc.Eval(raw)
		if err != nil {
			return nil, err
		}
		q, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("query must be a map")
		}
		u, err := url.Parse(r.url)
		if err != nil {
			return nil, err
		}
		values := u.Query()
		for _, k := range sortedKeys(q) {
			text, err := expr.Text(q[k])
			if err != nil {
				return nil, fmt.Errorf("query %s: %w", k, err)
			}
			values.Add(k, text)
		}
		u.RawQuery = values.Encode()
		r.url = u.String()
	}
	if raw, ok := p["headers"]; ok {
		v, err := sc.Eval(raw)
		if err != nil {
			return nil, err
		}
		if v != nil {
			h, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("headers must be a map")
			}
			for _, k := range sortedKeys(h) {
				text, err := expr.Text(h[k])
				if err != nil {
					return nil, fmt.Errorf("header %s: %w", k, err)
				}
				r.headers.Set(k, text)
			}
		}
	}
	if raw, ok := p["bearer"]; ok {
		token, err := evalString(sc, raw, "bearer")
		if err != nil {
			return nil, err
		}
		r.headers.Set("Authorization", "Bearer "+token)
	}
	if raw, ok := p["json"]; ok {
		v, err := sc.Eval(raw)
		if err != nil {
			return nil, err
		}
		if err := noMatchers(v, "json"); err != nil {
			return nil, err
		}
		b, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("json: %w", err)
		}
		r.body = b
		if r.headers.Get("Content-Type") == "" {
			r.headers.Set("Content-Type", "application/json")
		}
	}
	if raw, ok := p["body"]; ok {
		v, err := sc.Eval(raw)
		if err != nil {
			return nil, err
		}
		text, err := expr.Text(v)
		if err != nil {
			return nil, fmt.Errorf("body: %w", err)
		}
		r.body = []byte(text)
	}
	return r, nil
}

func send(ctx context.Context, r *request, timeout time.Duration) (*Response, *Exchange, error) {
	ex := &Exchange{Method: r.method, URL: r.url, RequestHeaders: flatten(r.headers, true), RequestBody: limit(string(r.body))}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.method, r.url, bytes.NewReader(r.body))
	if err != nil {
		ex.Error = err.Error()
		return nil, ex, err
	}
	req.Header = r.headers.Clone()
	start := time.Now()
	res, err := client.Do(req)
	if err != nil {
		ex.DurationMS = time.Since(start).Milliseconds()
		err = unwrapURLError(err)
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("no response within %s", timeout)
		}
		ex.Error = err.Error()
		return nil, ex, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	ex.DurationMS = time.Since(start).Milliseconds()
	if err != nil {
		ex.Error = err.Error()
		return nil, ex, err
	}
	ex.Status = res.StatusCode
	ex.ResponseHeaders = flatten(res.Header, false)
	ex.ResponseBody = limit(string(data))

	resp := &Response{Status: int64(res.StatusCode), Headers: map[string]any{}, Text: string(data), Exchange: ex}
	for k, v := range ex.ResponseHeaders {
		resp.Headers[k] = v
	}
	resp.Body = decodeBody(res.Header.Get("Content-Type"), data)
	return resp, ex, nil
}

// decodeBody parses JSON bodies; anything else stays text.
func decodeBody(contentType string, data []byte) any {
	trimmed := bytes.TrimSpace(data)
	looksJSON := len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[')
	if strings.Contains(contentType, "json") || looksJSON {
		if v, err := DecodeJSON(trimmed); err == nil {
			return v
		}
	}
	return string(data)
}

// DecodeJSON decodes JSON with integers as int64 and other numbers as float64.
func DecodeJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("unexpected data after the JSON value")
	}
	return numbers(v), nil
}

func numbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return f
	case map[string]any:
		for k, item := range x {
			x[k] = numbers(item)
		}
	case []any:
		for i, item := range x {
			x[i] = numbers(item)
		}
	}
	return v
}

// compareResponse matches an expectation {status, headers, body} against a response.
func compareResponse(expected any, resp *Response) []match.Mismatch {
	exp, ok := expected.(map[string]any)
	if !ok {
		return []match.Mismatch{{Path: "$", Expected: "a map with status, headers and/or body", Actual: match.Format(expected)}}
	}
	actual := map[string]any{"status": resp.Status, "headers": resp.Headers, "body": resp.Body}
	var out []match.Mismatch
	for _, k := range expectKeys {
		v, ok := exp[k]
		if !ok {
			continue
		}
		if h, isMap := v.(map[string]any); k == "headers" && isMap {
			lower := map[string]any{}
			for name, val := range h {
				lower[strings.ToLower(name)] = val
			}
			v = lower
		}
		out = append(out, match.Match("$."+k, v, actual[k])...)
	}
	return out
}

func evalString(sc Scenario, raw any, name string) (string, error) {
	v, err := sc.Eval(raw)
	if err != nil {
		return "", err
	}
	s, err := expr.Text(v)
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	return s, nil
}

func noMatchers(v any, where string) error {
	switch x := v.(type) {
	case *match.Matcher:
		return fmt.Errorf("%s: matcher %s can only be used in expectations, not in a request", where, x.Desc)
	case map[string]any:
		for _, item := range x {
			if err := noMatchers(item, where); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range x {
			if err := noMatchers(item, where); err != nil {
				return err
			}
		}
	}
	return nil
}

// flatten turns headers into lower-case names with joined values. Credentials
// are shortened when redact is set, so evidence can be shared safely.
func flatten(h http.Header, redact bool) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := map[string]string{}
	for k, v := range h {
		name := strings.ToLower(k)
		val := strings.Join(v, ", ")
		if redact && (name == "authorization" || name == "cookie" || name == "proxy-authorization") {
			val = Redact(val)
		}
		out[name] = val
	}
	return out
}

// Redact keeps the start of a long credential so evidence shows which one
// was used without disclosing it.
func Redact(v string) string {
	scheme, token, found := strings.Cut(v, " ")
	if !found {
		scheme, token = "", v
	}
	if len(token) > 12 {
		token = token[:8] + fmt.Sprintf("…(%d chars)", len(token))
	}
	if scheme == "" {
		return token
	}
	return scheme + " " + token
}

func limit(s string) string {
	if len(s) <= evidenceLimit {
		return s
	}
	return match.Truncate(s, evidenceLimit)
}

func unwrapURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
