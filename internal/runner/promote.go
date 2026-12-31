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

	featureText, stepsYAML, redacted := renderPromoted(featureName, scenarioName, hist.Entries)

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

func renderPromoted(featureName, scenarioName string, entries []HistoryEntry) (featureText, stepsYAML string, redacted int) {
	var fb strings.Builder
	fmt.Fprintf(&fb, "Feature: %s\n\n", featureName)
	fmt.Fprintf(&fb, "  Scenario: %s\n", scenarioName)

	prefix := strings.ReplaceAll(slug(scenarioName), "-", " ")
	if prefix == "" {
		prefix = "promoted"
	}

	var custom []promotedStepDef
	stepIdx := 0
	usedReqHeaders := sessionUsedRequestHeaders(entries)
	for _, e := range entries {
		if e.Kind == "step" {
			line, n := redactSensitiveHeaderStep(e.Sentence)
			redacted += n
			if !hasGherkinKeyword(line) {
				kw := "When "
				if e.Assertions > 0 {
					kw = "Then "
				}
				line = kw + line
			}
			fmt.Fprintf(&fb, "    %s\n", line)
			writePromotedDoc(&fb, e.DocString, e.DocMediaType)
			continue
		}
		if !usedReqHeaders {
			if line, doc, matched := matchBuiltinPromoted(e); matched {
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
		sanitized, n := sanitizePromotedParams(e.Params)
		redacted += n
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

func isSensitiveParamKey(name string) bool {
	switch strings.ToLower(name) {
	case "bearer", "token", "api_key", "apikey", "password", "secret", "access_token", "auth_token":
		return true
	default:
		return false
	}
}

func sanitizePromotedParams(params map[string]any) (map[string]any, int) {
	if params == nil {
		return nil, 0
	}
	out := make(map[string]any, len(params))
	redacted := 0
	for k, v := range params {
		if isSensitiveParamKey(k) {
			if s, ok := v.(string); ok && s != "" && !expr.HasTemplate(s) {
				out[k] = "{{ env.RAPIDE_TOKEN }}"
				redacted++
				continue
			}
		}
		if k == "headers" {
			if hm, ok := v.(map[string]any); ok {
				cleanH := make(map[string]any, len(hm))
				for hk, hv := range hm {
					if actions.IsSensitiveHeader(hk) {
						if s, isStr := hv.(string); isStr && s != "" && !expr.HasTemplate(s) {
							cleanH[hk] = "{{ env.RAPIDE_TOKEN }}"
							redacted++
							continue
						}
					}
					cleanH[hk] = hv
				}
				out[k] = cleanH
				continue
			}
		}
		out[k] = v
	}
	return out, redacted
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

// redactSensitiveHeaderStep replaces literal credential values in the built-in
// `the request header "<name>" is "<value>"` step sentence before committing.
func redactSensitiveHeaderStep(sentence string) (string, int) {
	lower := strings.ToLower(sentence)
	const marker = `the request header "`
	idx := strings.Index(lower, marker)
	if idx < 0 {
		return sentence, 0
	}
	rest := sentence[idx+len(marker):]
	name, after, ok := strings.Cut(rest, `" is "`)
	if !ok || !actions.IsSensitiveHeader(name) || !strings.HasSuffix(after, `"`) {
		return sentence, 0
	}
	val := after[:len(after)-1]
	if val == "" || expr.HasTemplate(val) {
		return sentence, 0
	}
	return sentence[:idx+len(marker)] + name + `" is "{{ env.RAPIDE_TOKEN }}"`, 1
}

func matchBuiltinPromoted(e HistoryEntry) (line, doc string, ok bool) {
	switch e.Action {
	case "http.request":
		return matchBuiltinHTTP(e.Params)
	case "expect.response":
		return matchBuiltinExpectResponse(e.Params)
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
