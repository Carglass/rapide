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
	"strconv"
	"strings"
	"time"

	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/match"
)

// evidenceLimit caps request and response bodies kept in timeline evidence.
const evidenceLimit = 64 << 10

func newHTTPClient() *http.Client {
	return &http.Client{
		// The system under test is observed as it answers: redirects are not followed.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func httpSpecs() []*Spec {
	return []*Spec{
		{
			Name:        "http.request",
			Source:      "bundled",
			Description: "Send an HTTP request and return {status, headers, body, text} as an observation",
			Observes:    true,
			Returns:     "{ status: int, headers: map<string,string>, body: any, text: string }",
			Params: []ParamSpec{
				{Name: "method", Type: "string", Description: "HTTP method (default GET)"},
				{Name: "path", Type: "string", Description: "Path on the sut participant, starting with /"},
				{Name: "url", Type: "string", Description: "Full URL (mutually exclusive with path)"},
				{Name: "query", Type: "object", Description: "Query parameters map"},
				{Name: "headers", Type: "object", Description: "HTTP headers map"},
				{Name: "bearer", Type: "string", Description: "Bearer token (sets Authorization header)"},
				{Name: "json", Type: "any", Description: "JSON request body"},
				{Name: "body", Type: "string", Description: "Raw text request body"},
				{Name: "timeout", Type: "duration", Description: "Per-attempt timeout (default 10s)"},
			},
			Validate: func(p map[string]any) error {
				_, hasPath := p["path"]
				_, hasURL := p["url"]
				if hasPath == hasURL {
					return errors.New("give exactly one of path (on the SUT) or url")
				}
				if path, ok := p["path"].(string); ok && !strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "{{") {
					return errors.New("path must start with /")
				}
				_, hasJSON := p["json"]
				_, hasBody := p["body"]
				if hasJSON && hasBody {
					return errors.New("give json or body, not both")
				}
				return literalDuration("timeout", p["timeout"])
			},
			ValidateExpect:     validateHTTPExpect,
			Normalize:          normalizeHTTPExpect,
			SanitizeMismatches: sanitizeHTTPMismatches,
			Observe:            httpObserve,
		},

		{
			Name:        "expect.response",
			Source:      "bundled",
			Description: "Check the last HTTP observation against {status, headers, body, text}",
			Params: []ParamSpec{
				{Name: "status", Type: "int", Description: "Expected HTTP status code or matcher"},
				{Name: "headers", Type: "object", Description: "Expected HTTP response headers (case-insensitive keys)"},
				{Name: "body", Type: "any", Description: "Expected JSON subset or text matcher"},
				{Name: "text", Type: "string", Description: "Expected raw response text or matcher"},
			},
			Validate: func(p map[string]any) error {
				if len(p) == 0 {
					return errors.New("requires at least one of status, headers, body, or text")
				}
				return validateHTTPExpect(p)
			},
			Run: func(_ context.Context, sc Scenario, p map[string]any) error {
				obs, ev := sc.ObservationByAlias("response")
				if obs == nil {
					return errors.New("there is no response to check yet: expect.response checks the last http.request")
				}
				expected, err := sc.Eval(p)
				if err != nil {
					return err
				}
				expected = normalizeHTTPExpect(expected)
				if err := validateHTTPExpect(expected); err != nil {
					return fmt.Errorf("expect.response: %w", err)
				}
				sc.RecordAssertion(AssertionRecord{
					Action:          "expect.response",
					Expected:        expected,
					Actual:          obs,
					ExpectRaw:       p,
					Alias:           "response",
					RebindOnlyAlias: true,
					Normalize:       normalizeHTTPExpect,
				})
				if ms := match.Match("$", expected, obs); len(ms) > 0 {
					ms = sc.SanitizeMismatches(ms, obs)
					return &ExpectationError{Kind: "assertion", Message: "response did not match", Mismatches: ms, Evidence: ev}
				}
				return nil
			},
		},
	}
}

func validateHTTPExpect(raw any) error {
	if raw == nil {
		return nil
	}
	if s, ok := raw.(string); ok && expr.HasTemplate(s) {
		return nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return errors.New("expected a map with status, headers, body and/or text")
	}
	for k, v := range m {
		if !contains([]string{"status", "headers", "body", "text"}, k) {
			return fmt.Errorf("unknown key %q (expected status, headers, body or text)", k)
		}
		if k == "body" || k == "headers" {
			if sub, isMap := v.(map[string]any); isMap && len(sub) == 0 {
				return fmt.Errorf("%s: empty map {} matches everything; specify at least one field to check", k)
			}
		}
	}
	return nil
}

func normalizeHTTPExpect(expected any) any {
	m, ok := expected.(map[string]any)
	if !ok {
		return expected
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if k == "headers" {
			if h, isMap := v.(map[string]any); isMap {
				lower := make(map[string]any, len(h))
				for name, val := range h {
					lower[strings.ToLower(name)] = val
				}
				v = lower
			}
		}
		out[k] = v
	}
	return out
}

type httpRequestSpec struct {
	method  string
	url     string
	path    string
	headers http.Header
	body    []byte
}

func httpObserve(ctx context.Context, sc Scenario, p map[string]any) (*Result, error) {
	req, err := buildHTTPRequest(sc, p)
	if err != nil {
		return nil, err
	}
	timeout, err := duration(sc, p["timeout"], 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("timeout: %w", err)
	}
	obs, rawHeader, ev, eventData, sendErr := sendHTTP(ctx, req, timeout)
	res := &Result{
		Observation:        obs,
		Alias:              "response",
		Events:             []Event{{Kind: "http", Data: eventData}},
		Evidence:           ev,
		SanitizeMismatches: makeHTTPSanitizer(req.headers, rawHeader),
	}
	if req.path != "" {
		res.Coverage = []CoveragePoint{{Surface: "http", ID: req.method + " " + req.path}}
	}
	if sendErr != nil {
		return res, &ObserveError{
			Err:      fmt.Errorf("%s %s failed: %w", req.method, req.url, sendErr),
			Evidence: ev,
		}
	}
	return res, nil
}

func buildHTTPRequest(sc Scenario, p map[string]any) (*httpRequestSpec, error) {
	r := &httpRequestSpec{method: "GET", headers: http.Header{}}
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
		sutBase, err := resolveSUTURL(sc)
		if err != nil {
			return nil, err
		}
		r.path = path
		r.url = strings.TrimSuffix(sutBase, "/") + path
	} else {
		u, err := evalString(sc, p["url"], "url")
		if err != nil {
			return nil, err
		}
		r.url = u
		if parsed, err := url.Parse(u); err == nil {
			r.path = parsed.Path
		}
	}
	if raw, ok := p["query"]; ok {
		v, err := sc.Eval(raw)
		if err != nil {
			return nil, err
		}
		q, ok := v.(map[string]any)
		if !ok {
			return nil, errors.New("query must be a map")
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
				return nil, errors.New("headers must be a map")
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
	if tp := sc.Context().Traceparent; tp != "" && r.headers.Get("Traceparent") == "" {
		r.headers.Set("Traceparent", tp)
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

func resolveSUTURL(sc Scenario) (string, error) {
	if sutMap := sc.Context().SUT; sutMap != nil {
		if u, ok := sutMap["url"].(string); ok && u != "" {
			return u, nil
		}
	}
	if sutMap, ok := sc.Context().Participants["sut"].(map[string]any); ok {
		if u, ok := sutMap["url"].(string); ok && u != "" {
			return u, nil
		}
	}
	return "", errors.New("http.request with path: requires a sut participant with a URL (or pass url:)")
}

func sendHTTP(ctx context.Context, r *httpRequestSpec, timeout time.Duration) (map[string]any, http.Header, []EvidenceItem, map[string]any, error) {
	reqHeaders := flattenHeaders(r.headers, true)
	reqBody := limitBody(string(r.body))
	reqLine := r.method + " " + r.url
	if reqBody != "" {
		reqLine += "  " + oneLine(reqBody, 300)
	}
	eventData := map[string]any{
		"method":          r.method,
		"url":             r.url,
		"request_headers": reqHeaders,
	}
	if reqBody != "" {
		eventData["request_body"] = reqBody
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, r.method, r.url, bytes.NewReader(r.body))
	if err != nil {
		eventData["error"] = err.Error()
		ev := []EvidenceItem{
			{Label: "request", Value: reqLine},
			{Label: "response", Value: "none: " + err.Error()},
		}
		return nil, nil, ev, eventData, err
	}
	req.Header = r.headers.Clone()
	start := time.Now()
	res, err := newHTTPClient().Do(req)
	if err != nil {
		dur := time.Since(start).Milliseconds()
		eventData["duration_ms"] = dur
		err = unwrapURLError(err)
		if errors.Is(err, context.DeadlineExceeded) {
			if ctx.Err() == context.DeadlineExceeded {
				err = deadlineError("no response before deadline")
			} else {
				err = fmt.Errorf("no response within %s", timeout)
			}
		}
		eventData["error"] = err.Error()
		ev := []EvidenceItem{
			{Label: "request", Value: reqLine},
			{Label: "response", Value: "none: " + err.Error()},
		}
		return nil, nil, ev, eventData, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	dur := time.Since(start).Milliseconds()
	eventData["duration_ms"] = dur
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			if ctx.Err() == context.DeadlineExceeded {
				err = deadlineError("no response before deadline")
			} else {
				err = fmt.Errorf("no response within %s", timeout)
			}
		}
		eventData["error"] = err.Error()
		ev := []EvidenceItem{
			{Label: "request", Value: reqLine},
			{Label: "response", Value: "none: " + err.Error()},
		}
		return nil, res.Header, ev, eventData, err
	}
	// Redact sensitive response headers in persisted timeline events while keeping
	// raw headers in the observation so scenarios can round-trip Set-Cookie, etc.
	redactedRespHeaders := flattenHeaders(res.Header, true)
	rawRespHeaders := flattenHeaders(res.Header, false)
	respBody := limitBody(string(data))
	eventData["status"] = res.StatusCode
	eventData["response_headers"] = redactedRespHeaders
	if respBody != "" {
		eventData["response_body"] = respBody
	}

	headersAny := make(map[string]any, len(rawRespHeaders))
	for k, v := range rawRespHeaders {
		headersAny[k] = v
	}
	obs := map[string]any{
		"status":  int64(res.StatusCode),
		"headers": headersAny,
		"body":    decodeHTTPBody(res.Header.Get("Content-Type"), data),
		"text":    string(data),
	}
	respLine := fmt.Sprintf("%d in %s", res.StatusCode, formatDurationMS(dur))
	if respBody != "" {
		respLine += "  " + oneLine(respBody, 500)
	}
	ev := []EvidenceItem{
		{Label: "request", Value: reqLine},
		{Label: "response", Value: respLine},
	}
	return obs, res.Header, ev, eventData, nil
}

func decodeHTTPBody(contentType string, data []byte) any {
	trimmed := bytes.TrimSpace(data)
	looksJSON := len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[')
	if strings.Contains(contentType, "json") || looksJSON {
		if v, err := DecodeJSON(trimmed); err == nil {
			return v
		}
	}
	return string(data)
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

// deadlineError preserves context.DeadlineExceeded in the error chain while
// keeping a concise user-facing message.
type deadlineError string

func (e deadlineError) Error() string { return string(e) }
func (e deadlineError) Unwrap() error { return context.DeadlineExceeded }

func isSensitiveHTTPHeader(lowerName string) bool { return IsSensitiveHeader(lowerName) }

// makeHTTPSanitizer returns a composable, idempotent mismatch sanitizer that
// redacts sensitive header leaf paths ($.headers.<name>) and any raw sensitive
// header values (full, per-header before flattening, Authorization bearer token,
// cookie name=value & bare value, Go-quoted, JSON-escaped, and match.Truncate-cut
// prefixes) captured from request and response headers. It never rebuilds
// m.Actual from raw obs, so composing sanitizers across multiple observations
// cannot undo earlier redactions.
func makeHTTPSanitizer(headerSets ...http.Header) func([]match.Mismatch, any) []match.Mismatch {
	var secrets [][2]string
	seen := map[string]bool{}
	addSecret := func(raw string) {
		if raw == "" || seen[raw] {
			return
		}
		red := Redact(raw)
		if red == raw {
			return
		}
		seen[raw] = true
		secrets = append(secrets, [2]string{raw, red})
	}
	for _, rawHeader := range headerSets {
		for k, vals := range rawHeader {
			lk := strings.ToLower(k)
			if !isSensitiveHTTPHeader(lk) || len(vals) == 0 {
				continue
			}
			// Register both the flattened comma-joined value and each individual
			// header line (preserving multiple Set-Cookie boundaries).
			// For Set-Cookie, RFC 6265 places cookie-name=cookie-value in the first
			// semicolon-delimited segment only; subsequent segments are attributes
			// (Path, Domain, Expires, etc.) and must not be registered as secrets.
			addSecret(strings.Join(vals, ", "))
			for _, raw := range vals {
				addSecret(raw)
				switch lk {
				case "authorization", "proxy-authorization":
					if _, token, ok := strings.Cut(strings.TrimSpace(raw), " "); ok {
						token = strings.TrimSpace(token)
						if len(token) > 12 {
							addSecret(token)
						}
					}
				case "set-cookie":
					first, _, _ := strings.Cut(raw, ";")
					first = strings.TrimSpace(first)
					if eq := strings.IndexByte(first, '='); eq > 0 {
						val := strings.TrimSpace(first[eq+1:])
						if len(val) > 12 {
							addSecret(first)
							addSecret(val)
						}
					}
				case "cookie":
					for part := range strings.SplitSeq(raw, ";") {
						part = strings.TrimSpace(part)
						if eq := strings.IndexByte(part, '='); eq > 0 {
							val := strings.TrimSpace(part[eq+1:])
							if len(val) > 12 {
								addSecret(part)
								addSecret(val)
							}
						}
					}
				}
			}
		}
	}
	// Replace longer secrets first so full headers win over bare cookie values.
	sort.Slice(secrets, func(i, j int) bool {
		if len(secrets[i][0]) != len(secrets[j][0]) {
			return len(secrets[i][0]) > len(secrets[j][0])
		}
		return secrets[i][0] < secrets[j][0]
	})
	return func(ms []match.Mismatch, curObs any) []match.Mismatch {
		out := make([]match.Mismatch, len(ms))
		copy(out, ms)
		// Run exact/escaped/truncated secret-text redaction before path-based
		// leaf redaction so captured secrets preserve their true full length.
		for i := range out {
			for _, pair := range secrets {
				out[i].Path = redactSecretText(out[i].Path, pair[0], pair[1])
				out[i].Actual = redactSecretText(out[i].Actual, pair[0], pair[1])
				out[i].Expected = redactSecretText(out[i].Expected, pair[0], pair[1])
				out[i].Reason = redactSecretText(out[i].Reason, pair[0], pair[1])
			}
		}
		return sanitizeHTTPMismatches(out, curObs)
	}
}

// redactSecretText replaces raw (plus its Go-quoted and JSON-escaped forms and
// any match.Truncate-cut prefix ending in "…(<n> more bytes)") with red.
// Idempotent across all header formats, including scheme-prefixed auth tokens.
func redactSecretText(text, raw, red string) string {
	if text == "" || raw == "" {
		return text
	}
	text = replaceRawOrTruncated(text, raw, red)
	if sq := strconv.Quote(raw); len(sq) >= 2 {
		sqInner := sq[1 : len(sq)-1]
		if sqInner != raw {
			redSq := strconv.Quote(red)
			redInner := redSq[1 : len(redSq)-1]
			text = replaceRawOrTruncated(text, sqInner, redInner)
		}
	}
	if jb, err := json.Marshal(raw); err == nil && len(jb) >= 2 {
		jsonInner := string(jb[1 : len(jb)-1])
		if jsonInner != raw {
			redInner := red
			if rjb, err := json.Marshal(red); err == nil && len(rjb) >= 2 {
				redInner = string(rjb[1 : len(rjb)-1])
			}
			text = replaceRawOrTruncated(text, jsonInner, redInner)
		}
	}
	return text
}

func replaceRawOrTruncated(text, secret, red string) string {
	text = strings.ReplaceAll(text, secret, red)
	// Handle strings/maps truncated by match.Format (ending with "…(<n> more bytes)").
	if len(secret) < 13 || !strings.Contains(text, " more bytes)") {
		return text
	}
	anchor := secret[:min(len(secret), 13)]
	var b strings.Builder
	i := 0
	changed := false
	for i < len(text) {
		idx := strings.Index(text[i:], anchor)
		if idx < 0 {
			b.WriteString(text[i:])
			break
		}
		pos := i + idx
		b.WriteString(text[i:pos])
		matched := 0
		for pos+matched < len(text) && matched < len(secret) && text[pos+matched] == secret[matched] {
			matched++
		}
		if matched >= 13 {
			if suffixLen := matchTruncateSuffix(text[pos+matched:]); suffixLen > 0 {
				b.WriteString(red)
				i = pos + matched + suffixLen
				changed = true
				continue
			}
		}
		b.WriteString(anchor)
		i = pos + len(anchor)
	}
	if !changed {
		return text
	}
	return b.String()
}

// matchTruncateSuffix returns the byte length of a leading match.Truncate
// marker ("…(<digits> more bytes)"), or 0 if s does not begin with one.
func matchTruncateSuffix(s string) int {
	const prefix = "…("
	const suffix = " more bytes)"
	if !strings.HasPrefix(s, prefix) {
		return 0
	}
	i := len(prefix)
	digits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
		digits++
	}
	if digits == 0 || !strings.HasPrefix(s[i:], suffix) {
		return 0
	}
	return i + len(suffix)
}

// sanitizeHTTPMismatches redacts sensitive leaf header paths ($.headers.<name>)
// in-place without rebuilding whole-object m.Actual from raw obs.
func sanitizeHTTPMismatches(ms []match.Mismatch, _ any) []match.Mismatch {
	out := make([]match.Mismatch, len(ms))
	for i, m := range ms {
		if after, ok := strings.CutPrefix(m.Path, "$.headers."); ok {
			hdr := strings.ToLower(after)
			if isSensitiveHTTPHeader(hdr) {
				m.Actual = redactQuoted(m.Actual)
				m.Expected = redactQuoted(m.Expected)
			}
		}
		out[i] = m
	}
	return out
}

func redactQuoted(s string) string {
	if u, err := strconv.Unquote(s); err == nil {
		if isAlreadyRedacted(u) {
			return s
		}
		return strconv.Quote(Redact(u))
	}
	return s
}

// isAlreadyRedacted reports whether s ends with Redact's "…(<digits> chars)"
// marker (distinguishing it from match.Truncate's "…(<digits> more bytes)").
func isAlreadyRedacted(s string) bool {
	if !strings.HasSuffix(s, " chars)") {
		return false
	}
	idx := strings.LastIndex(s, "…(")
	if idx < 0 {
		return false
	}
	digits := s[idx+len("…(") : len(s)-len(" chars)")]
	if len(digits) == 0 {
		return false
	}
	for i := range len(digits) {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	return true
}

func flattenHeaders(h http.Header, redact bool) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := map[string]string{}
	for k, v := range h {
		name := strings.ToLower(k)
		val := strings.Join(v, ", ")
		if redact && isSensitiveHTTPHeader(name) {
			val = Redact(val)
		}
		out[name] = val
	}
	return out
}

func limitBody(s string) string {
	if len(s) <= evidenceLimit {
		return s
	}
	return match.Truncate(s, evidenceLimit)
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	return match.Truncate(s, n)
}

func formatDurationMS(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", time.Duration(ms*int64(time.Millisecond)).Seconds())
}

func unwrapURLError(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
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
