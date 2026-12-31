package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

// PromoteOptions configures `rapide promote`.
type PromoteOptions struct {
	ConfigPath  string
	OutDir      string
	FeatureName string
	Name        string
	OutFeature  string
	OutSteps    string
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
	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout)
	if code != ExitPassed {
		return code
	}
	st, _, ok := activeSession(ctx, t.outBase)
	if !ok {
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  no live session is running\n  start one with: rapide up\n")
		return ExitConfig
	}
	var hist HistoryResult
	if err := sessionGet(ctx, st, "/history", &hist); err != nil {
		fmt.Fprintf(o.Stdout, "SESSION ERROR\n  %v\n", err)
		return ExitSUT
	}
	if len(hist.Entries) == 0 {
		fmt.Fprintf(o.Stdout, "PROMOTE FAILED\n  session has no recorded actions or steps yet\n")
		return ExitFailed
	}
	if hist.VerifiedCount == 0 {
		fmt.Fprintf(o.Stdout, "PROMOTE FAILED\n  session has 0 verified expectations (%d observed)\n  verify at least one expectation with --expect before promoting to a regression scenario\n", hist.ObservedCount)
		return ExitFailed
	}

	featureName := o.FeatureName
	if featureName == "" {
		featureName = "Promoted verification"
	}
	scenarioName := o.Name
	if scenarioName == "" {
		scenarioName = "Verified behaviour"
	}

	featureText, stepsYAML := renderPromoted(featureName, scenarioName, hist.Entries)

	if o.OutFeature != "" {
		if err := os.MkdirAll(filepath.Dir(o.OutFeature), 0o755); err != nil {
			fmt.Fprintf(o.Stdout, "PROMOTE ERROR\n  %v\n", err)
			return ExitConfig
		}
		if err := os.WriteFile(o.OutFeature, []byte(featureText), 0o644); err != nil {
			fmt.Fprintf(o.Stdout, "PROMOTE ERROR\n  %v\n", err)
			return ExitConfig
		}
		fmt.Fprintf(o.Stdout, "WROTE  %s\n", t.out.Abs(o.OutFeature))
	}
	if o.OutSteps != "" && stepsYAML != "" {
		if err := os.MkdirAll(filepath.Dir(o.OutSteps), 0o755); err != nil {
			fmt.Fprintf(o.Stdout, "PROMOTE ERROR\n  %v\n", err)
			return ExitConfig
		}
		if err := os.WriteFile(o.OutSteps, []byte(stepsYAML), 0o644); err != nil {
			fmt.Fprintf(o.Stdout, "PROMOTE ERROR\n  %v\n", err)
			return ExitConfig
		}
		fmt.Fprintf(o.Stdout, "WROTE  %s\n", t.out.Abs(o.OutSteps))
	}
	if o.OutFeature == "" {
		fmt.Fprint(o.Stdout, featureText)
		if stepsYAML != "" {
			fmt.Fprintf(o.Stdout, "\n# Add the step definitions below to .rapide/steps/promoted.yaml (or .rapide/rapide.yaml under steps:):\n%s", stepsYAML)
		}
	} else if o.OutSteps == "" && stepsYAML != "" {
		fmt.Fprintf(o.Stdout, "\n# Add the step definitions below to .rapide/steps/promoted.yaml (or pass --out-steps):\n%s", stepsYAML)
	}
	return ExitPassed
}

func renderPromoted(featureName, scenarioName string, entries []HistoryEntry) (featureText, stepsYAML string) {
	var fb strings.Builder
	fmt.Fprintf(&fb, "Feature: %s\n\n", featureName)
	fmt.Fprintf(&fb, "  Scenario: %s\n", scenarioName)

	var custom []promotedStepDef
	stepIdx := 0
	for _, e := range entries {
		if e.Kind == "step" {
			line := e.Sentence
			if !hasGherkinKeyword(line) {
				kw := "When "
				if e.Assertions > 0 {
					kw = "Then "
				}
				line = kw + line
			}
			fmt.Fprintf(&fb, "    %s\n", line)
			writePromotedDoc(&fb, e.DocString)
			continue
		}
		if line, doc, matched := matchBuiltinPromoted(e); matched {
			fmt.Fprintf(&fb, "    %s\n", line)
			writePromotedDoc(&fb, doc)
			continue
		}
		stepIdx++
		kw, yamlKw := "When", "when"
		verb := "runs"
		if e.Assertions > 0 {
			kw, yamlKw = "Then", "then"
			verb = "verifies"
		}
		pattern := fmt.Sprintf("session step %d %s %s", stepIdx, verb, e.Action)
		fmt.Fprintf(&fb, "    %s %s\n", kw, pattern)
		custom = append(custom, promotedStepDef{
			Keyword: yamlKw,
			Pattern: pattern,
			Action:  e.Action,
			Params:  e.Params,
		})
	}
	if len(custom) > 0 {
		stepsYAML = renderPromotedStepsYAML(custom)
	}
	return fb.String(), stepsYAML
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
	if !hasPath {
		return "", "", false
	}
	method := "GET"
	if m, hasM := p["method"].(string); hasM && m != "" {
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

func writePromotedDoc(fb *strings.Builder, doc string) {
	if doc == "" {
		return
	}
	fmt.Fprintf(fb, "      \"\"\"json\n")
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
