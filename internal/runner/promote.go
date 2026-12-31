package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/Carglass/rapide/internal/actions"
	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/steps"
)

// PromoteOptions configures `rapide promote`.
type PromoteOptions struct {
	ConfigPath  string
	OutDir      string
	FeatureName string
	Name        string
	OutFeature  string
	OutSteps    string
	Force       bool
	Stdout      io.Writer
}

type promotedStepDef struct {
	Keyword string
	Pattern string
	Action  string
	Params  map[string]any
}

// Promote renders the active live session's verified history as a Gherkin
// scenario (plus any custom YAML step definitions needed), bridging interactive
// verification into the committed regression suite.
func Promote(ctx context.Context, o PromoteOptions) int {
	cwd, _ := os.Getwd()
	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout, false, true)
	if code != ExitPassed {
		return code
	}
	probe := probeSession(ctx, t.outBase, t.cfgPath)
	if probe.err != nil {
		return emitClientError(o.Stdout, false, "SESSION ERROR", probe.err.Error(), probe.exitCode)
	}
	if !probe.active {
		return emitClientError(o.Stdout, false, "SESSION ERROR", "no live session is running\nstart one with: rapide up", ExitConfig)
	}
	var hist HistoryResult
	if err := sessionGet(ctx, probe.state, "/history", &hist); err != nil {
		return emitSessionCallError(ctx, o.Stdout, false, err)
	}
	if len(hist.Entries) == 0 {
		fmt.Fprintf(o.Stdout, "PROMOTE FAILED\n  session has no recorded actions or steps yet\n")
		return ExitFailed
	}
	if hist.VerifiedCount == 0 {
		fmt.Fprintf(o.Stdout, "PROMOTE FAILED\n  session has 0 verified expectations (%d observed)\n  verify at least one expectation with --expect before promoting to a regression scenario\n", hist.ObservedCount)
		return ExitFailed
	}

	// Decode RawParams with int64 precision preserved.
	for i := range hist.Entries {
		if len(hist.Entries[i].RawParams) > 0 && string(hist.Entries[i].RawParams) != "null" {
			if decoded, err := actions.DecodeJSON(hist.Entries[i].RawParams); err == nil {
				if m, ok := decoded.(map[string]any); ok {
					hist.Entries[i].Params = m
				}
			}
		}
	}

	featureName := o.FeatureName
	if featureName == "" {
		featureName = "Promoted verification"
	}
	scenarioName := o.Name
	if scenarioName == "" {
		scenarioName = "Verified behaviour"
	}
	stepPrefix := derivePromotePrefix(o.Name, o.FeatureName, o.OutFeature, o.OutSteps)
	stepReg, _ := steps.New(t.cfg)

	featureText, stepsYAML, redacted := renderPromoted(featureName, scenarioName, stepPrefix, hist.Entries, stepReg)

	if err := writePromotedFiles(o, t, featureText, stepsYAML); err != nil {
		fmt.Fprintf(o.Stdout, "PROMOTE ERROR\n  %v\n", err)
		return ExitConfig
	}
	if o.OutFeature == "" {
		fmt.Fprint(o.Stdout, featureText)
		if stepsYAML != "" {
			fmt.Fprintf(o.Stdout, "\n# Add the step definitions below to .rapide/steps/promoted.yaml (or .rapide/rapide.yaml under steps:):\n%s", stepsYAML)
		}
	} else if o.OutSteps == "" && stepsYAML != "" {
		fmt.Fprintf(o.Stdout, "\n# Add the step definitions below to .rapide/steps/promoted.yaml (or pass --out-steps):\n%s", stepsYAML)
	}
	if redacted > 0 {
		fmt.Fprintf(o.Stdout, "\n# Note: %d literal secret parameter(s) were replaced with {{ env.RAPIDE_TOKEN }} to avoid committing credentials.\n", redacted)
	}
	return ExitPassed
}

func writePromotedFiles(o PromoteOptions, t sessionTarget, featureText, stepsYAML string) error {
	if o.OutFeature != "" && o.OutSteps != "" && stepsYAML != "" {
		if filepath.Clean(o.OutFeature) == filepath.Clean(o.OutSteps) {
			return fmt.Errorf("--out-feature and --out-steps must be different paths (both are %s)", o.OutFeature)
		}
	}
	// Pre-check both destination paths before writing either so a failure never
	// leaves half-written files behind.
	if !o.Force {
		if o.OutFeature != "" {
			if err := checkNotExists(o.OutFeature); err != nil {
				return err
			}
		}
		if o.OutSteps != "" && stepsYAML != "" {
			if err := checkNotExists(o.OutSteps); err != nil {
				return err
			}
		}
	}
	if o.OutFeature != "" {
		if err := writeFileCreatingDir(o.OutFeature, []byte(featureText)); err != nil {
			return err
		}
		fmt.Fprintf(o.Stdout, "WROTE  %s\n", t.out.Abs(o.OutFeature))
	}
	if o.OutSteps != "" && stepsYAML != "" {
		if err := writeFileCreatingDir(o.OutSteps, []byte(stepsYAML)); err != nil {
			return err
		}
		fmt.Fprintf(o.Stdout, "WROTE  %s\n", t.out.Abs(o.OutSteps))
	}
	return nil
}

func checkNotExists(path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists (pass --force to overwrite)", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func writeFileCreatingDir(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func renderPromoted(featureName, scenarioName, stepPrefix string, entries []HistoryEntry, stepReg *steps.Registry) (featureText, stepsYAML string, redacted int) {
	var fb strings.Builder
	fmt.Fprintf(&fb, "Feature: %s\n\n", featureName)
	fmt.Fprintf(&fb, "  Scenario: %s\n", scenarioName)

	prefix := stepPrefix
	if prefix == "" {
		prefix = "promoted"
	}

	var custom []promotedStepDef
	stepIdx := 0
	usedReqHeaders := sessionUsedRequestHeaders(entries)
	for _, e := range entries {
		if e.Kind == "step" {
			// If this step sets a sensitive HTTP header with a literal secret, emit
			// a custom YAML step using CEL so {{ env.RAPIDE_TOKEN }} evaluates at runtime.
			if hdrName, kw, isSensitive := parseSensitiveHeaderStep(e.Sentence); isSensitive {
				stepIdx++
				redacted++
				pattern := fmt.Sprintf("%s step %d sets sensitive header %s", prefix, stepIdx, strings.ToLower(hdrName))
				fmt.Fprintf(&fb, "    %s %s\n", kw, pattern)
				custom = append(custom, promotedStepDef{
					Keyword: strings.ToLower(kw),
					Pattern: pattern,
					Action:  "set",
					Params:  map[string]any{"request_headers." + hdrName: "{{ env.RAPIDE_TOKEN }}"},
				})
				continue
			}
			line := e.Sentence
			if !hasGherkinKeyword(line) {
				kw := "When "
				if e.Assertions > 0 {
					kw = "Then "
				}
				line = kw + line
			}
			docStr, docRedacted := sanitizePromotedDocString(e.DocString)
			redacted += docRedacted
			fmt.Fprintf(&fb, "    %s\n", line)
			writePromotedDoc(&fb, docStr, e.DocMediaType)
			continue
		}
		// Always sanitize parameters BEFORE deciding whether built-in step
		// conversion applies, so credentials never leak into committed .feature files.
		sanitized, n := sanitizePromotedMap(e.Params)
		redacted += n
		if n == 0 && !usedReqHeaders {
			if line, doc, matched := matchBuiltinPromoted(e.Action, sanitized); matched && resolvesToBuiltin(stepReg, line) {
				fmt.Fprintf(&fb, "    %s\n", line)
				writePromotedDoc(&fb, doc, "json")
				continue
			}
		}
		stepIdx++
		kw, yamlKw := "When", "when"
		verb := "runs"
		if e.Assertions > 0 {
			kw, yamlKw = "Then", "then"
			verb = "verifies"
		}
		pattern := fmt.Sprintf("%s step %d %s %s", prefix, stepIdx, verb, e.Action)
		fmt.Fprintf(&fb, "    %s %s\n", kw, pattern)
		custom = append(custom, promotedStepDef{
			Keyword: yamlKw,
			Pattern: pattern,
			Action:  e.Action,
			Params:  sanitized,
		})
	}
	if len(custom) > 0 {
		stepsYAML = renderPromotedStepsYAML(custom)
	}
	return fb.String(), stepsYAML, redacted
}

func sanitizePromotedDocString(raw string) (string, int) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || (!strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[")) {
		return raw, 0
	}
	decoded, err := actions.DecodeJSON([]byte(trimmed))
	if err != nil {
		return raw, 0
	}
	cleaned, n := sanitizePromotedValue(decoded)
	if n == 0 {
		return raw, 0
	}
	data, err := json.MarshalIndent(cleaned, "", "  ")
	if err != nil {
		return raw, 0
	}
	return string(data), n
}

func resolvesToBuiltin(stepReg *steps.Registry, fullLine string) bool {
	if stepReg == nil {
		return false
	}
	_, _, text := splitStepSentence(fullLine)
	m, err := stepReg.Find(text)
	return err == nil && m != nil && m.Def != nil && m.Def.Builtin
}

func derivePromotePrefix(name, featureName, outFeature, outSteps string) string {
	for _, candidate := range []string{name, featureName} {
		if s := strings.ReplaceAll(slug(candidate), "-", " "); s != "" {
			return s
		}
	}
	for _, p := range []string{outFeature, outSteps} {
		if p != "" {
			base := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
			if s := strings.ReplaceAll(slug(base), "-", " "); s != "" {
				return s
			}
		}
	}
	return "promoted"
}

func isSensitiveParamKey(name string) bool {
	switch strings.ToLower(name) {
	case "bearer", "token", "api_key", "apikey", "password", "secret", "access_token", "auth_token":
		return true
	default:
		return false
	}
}

func isSensitiveTargetPath(key string) bool {
	lower := strings.ToLower(key)
	if isSensitiveParamKey(lower) || actions.IsSensitiveHeader(lower) {
		return true
	}
	// Handle dotted or bracketed targets such as request_headers.Authorization or request_headers['Cookie'].
	if after, ok := strings.CutPrefix(lower, "request_headers."); ok {
		return actions.IsSensitiveHeader(after)
	}
	if after, ok := strings.CutPrefix(lower, "request_headers["); ok {
		trimmed := strings.Trim(strings.TrimSuffix(after, "]"), `"'`)
		return actions.IsSensitiveHeader(trimmed)
	}
	return false
}

func sanitizePromotedMap(params map[string]any) (map[string]any, int) {
	if params == nil {
		return nil, 0
	}
	out := make(map[string]any, len(params))
	redacted := 0
	for k, v := range params {
		if isSensitiveTargetPath(k) {
			if s, ok := v.(string); ok && s != "" && !expr.HasTemplate(s) {
				out[k] = "{{ env.RAPIDE_TOKEN }}"
				redacted++
				continue
			}
		}
		if k == "headers" || k == "request_headers" {
			if hm, ok := v.(map[string]any); ok {
				cleanH, n := sanitizePromotedMap(hm)
				out[k] = cleanH
				redacted += n
				continue
			}
		}
		cleaned, n := sanitizePromotedValue(v)
		out[k] = cleaned
		redacted += n
	}
	return out, redacted
}

func sanitizePromotedValue(v any) (any, int) {
	switch x := v.(type) {
	case map[string]any:
		return sanitizePromotedMap(x)
	case []any:
		out := make([]any, len(x))
		redacted := 0
		for i, item := range x {
			cleaned, n := sanitizePromotedValue(item)
			out[i] = cleaned
			redacted += n
		}
		return out, redacted
	default:
		return v, 0
	}
}

func sessionUsedRequestHeaders(entries []HistoryEntry) bool {
	for _, e := range entries {
		if e.Kind == "step" && strings.Contains(strings.ToLower(e.Sentence), "request header") {
			return true
		}
		if e.Kind == "action" && e.Action == "set" {
			for k := range e.Params {
				if strings.HasPrefix(k, "request_headers") {
					return true
				}
			}
		}
	}
	return false
}

// parseSensitiveHeaderStep detects built-in `the request header "<name>" is "<value>"`
// (any mix of double or single quotes) with a non-templated sensitive header value.
func parseSensitiveHeaderStep(sentence string) (headerName, keyword string, isSensitive bool) {
	kw := "Given"
	for _, prefix := range []string{"Given ", "When ", "Then ", "And ", "But "} {
		if len(sentence) > len(prefix) && strings.EqualFold(sentence[:len(prefix)], prefix) {
			kw = strings.TrimSpace(prefix)
			break
		}
	}
	lower := strings.ToLower(sentence)
	const marker = "the request header "
	idx := strings.Index(lower, marker)
	if idx < 0 {
		return "", "", false
	}
	rest := strings.TrimSpace(sentence[idx+len(marker):])
	name, afterName, ok := unquoteLeadingArg(rest)
	if !ok || !actions.IsSensitiveHeader(name) {
		return "", "", false
	}
	afterIs, ok := strings.CutPrefix(strings.TrimSpace(afterName), "is ")
	if !ok {
		return "", "", false
	}
	val, tail, ok := unquoteLeadingArg(strings.TrimSpace(afterIs))
	if !ok || strings.TrimSpace(tail) != "" || val == "" || expr.HasTemplate(val) {
		return "", "", false
	}
	return name, kw, true
}

func unquoteLeadingArg(s string) (val, rest string, ok bool) {
	if len(s) < 2 || (s[0] != '"' && s[0] != '\'') {
		return "", "", false
	}
	q := s[0]
	for i := 1; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == q {
			return s[1:i], s[i+1:], true
		}
	}
	return "", "", false
}

func matchBuiltinPromoted(action string, params map[string]any) (line, doc string, ok bool) {
	switch action {
	case "http.request":
		return matchBuiltinHTTP(params)
	case "expect.response":
		return matchBuiltinExpectResponse(params)
	default:
		return "", "", false
	}
}

func matchBuiltinHTTP(p map[string]any) (line, doc string, ok bool) {
	pathStr, hasPath := p["path"].(string)
	if !hasPath || expr.HasTemplate(pathStr) {
		return "", "", false
	}
	method := "GET"
	if m, hasM := p["method"].(string); hasM && m != "" {
		if expr.HasTemplate(m) {
			return "", "", false
		}
		method = strings.ToUpper(m)
	}
	for k := range p {
		if k != "method" && k != "path" && k != "json" {
			return "", "", false
		}
	}
	if body, hasJSON := p["json"]; hasJSON {
		data, err := json.MarshalIndent(body, "", "  ")
		if err != nil {
			return "", "", false
		}
		return fmt.Sprintf("When I send a %s request to %q with:", method, pathStr), string(data), true
	}
	return fmt.Sprintf("When I send a %s request to %q", method, pathStr), "", true
}

func matchBuiltinExpectResponse(p map[string]any) (line, doc string, ok bool) {
	if len(p) != 1 {
		return "", "", false
	}
	st, hasStatus := p["status"]
	if !hasStatus {
		return "", "", false
	}
	switch v := st.(type) {
	case int64:
		return fmt.Sprintf("Then the response status is %d", v), "", true
	case float64:
		if float64(int64(v)) == v {
			return fmt.Sprintf("Then the response status is %d", int64(v)), "", true
		}
	}
	return "", "", false
}

func writePromotedDoc(fb *strings.Builder, doc, mediaType string) {
	if doc == "" {
		return
	}
	if mediaType != "" {
		fmt.Fprintf(fb, "      \"\"\"%s\n", mediaType)
	} else {
		fmt.Fprintf(fb, "      \"\"\"\n")
	}
	for line := range strings.SplitSeq(strings.TrimRight(doc, "\n"), "\n") {
		fmt.Fprintf(fb, "      %s\n", line)
	}
	fmt.Fprintf(fb, "      \"\"\"\n")
}

type yamlPromotedStep struct {
	Given string           `yaml:"given,omitempty"`
	When  string           `yaml:"when,omitempty"`
	Then  string           `yaml:"then,omitempty"`
	Do    []map[string]any `yaml:"do"`
}

type yamlPromotedDoc struct {
	Steps []yamlPromotedStep `yaml:"steps"`
}

func renderPromotedStepsYAML(defs []promotedStepDef) string {
	list := make([]yamlPromotedStep, 0, len(defs))
	for _, d := range defs {
		item := yamlPromotedStep{Do: []map[string]any{{d.Action: d.Params}}}
		switch d.Keyword {
		case "given":
			item.Given = d.Pattern
		case "then":
			item.Then = d.Pattern
		default:
			item.When = d.Pattern
		}
		list = append(list, item)
	}
	var buf strings.Builder
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(yamlPromotedDoc{Steps: list}); err != nil {
		return ""
	}
	_ = enc.Close()
	return buf.String()
}

func hasGherkinKeyword(s string) bool {
	for _, prefix := range []string{"Given ", "When ", "Then ", "And ", "But "} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}
