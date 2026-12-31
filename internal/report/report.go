// Package report holds the results of a run and writes them as report.json,
// junit.xml and terminal output. It is protocol-agnostic: capabilities attach
// structured evidence items rather than protocol-specific types.
package report

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Carglass/rapide/internal/match"
)

// Statuses of scenarios, steps and runs.
const (
	Passed  = "passed"
	Failed  = "failed"
	Skipped = "skipped"
	Errored = "error" // the run could not start: configuration, undefined steps, participant start
)

// Report is the result of a run. report.json is this struct.
type Report struct {
	Version      string          `json:"rapide_version"`
	RunID        string          `json:"run_id"`
	Seed         int64           `json:"seed"`
	StartedAt    time.Time       `json:"started_at"`
	DurationMS   int64           `json:"duration_ms"`
	Status       string          `json:"status"`
	Config       string          `json:"config"`
	Provenance   *Provenance     `json:"provenance,omitempty"`
	Summary      Summary         `json:"summary"`
	SUT          *SUT            `json:"sut,omitempty"`
	Participants []*Participant  `json:"participants,omitempty"`
	EvidenceGaps []string        `json:"evidence_gaps,omitempty"`
	Coverage     []CoveragePoint `json:"coverage,omitempty"`
	Error        *RunError       `json:"error,omitempty"`
	Scenarios    []*Scenario     `json:"scenarios"`
}

// Provenance hashes the verifier definition so CI and reviewers can detect
// verifier changes separately from SUT changes.
type Provenance struct {
	VerifierHash string                          `json:"verifier_hash"`
	ConfigHash   string                          `json:"config_hash"`
	Files        map[string]string               `json:"files,omitempty"`
	Capabilities map[string]CapabilityProvenance `json:"capabilities,omitempty"`
}

// CapabilityProvenance records the identity of one project capability.
type CapabilityProvenance struct {
	Command      []string `json:"command"`
	Lifecycle    string   `json:"lifecycle"`
	ManifestHash string   `json:"manifest_hash"`
	ScriptHash   string   `json:"script_hash,omitempty"`
}

// Summary counts scenarios by status and total evaluated assertions.
type Summary struct {
	Scenarios  int `json:"scenarios"`
	Passed     int `json:"passed"`
	Failed     int `json:"failed"`
	Skipped    int `json:"skipped"`
	Assertions int `json:"assertions"`
}

// SUT describes the primary system under test as it ran.
type SUT struct {
	Command  []string `json:"command"`
	Dir      string   `json:"dir"`
	URL      string   `json:"url,omitempty"`
	ReadyMS  int64    `json:"ready_ms"`
	Log      string   `json:"log"`
	ExitCode *int     `json:"exit_code,omitempty"` // set when it stopped on its own
}

// Participant describes any managed process supervised by the run.
type Participant struct {
	Name     string   `json:"name"`
	Role     string   `json:"role"` // sut or service
	Command  []string `json:"command"`
	Dir      string   `json:"dir"`
	URL      string   `json:"url,omitempty"`
	Port     int      `json:"port,omitempty"`
	ReadyMS  int64    `json:"ready_ms"`
	Log      string   `json:"log"`
	ExitCode *int     `json:"exit_code,omitempty"`
}

// EvidenceItem is one protocol-agnostic diagnostic key/value pair attached to
// a failed step (e.g. request/response, command/exit_code, query/rows).
type EvidenceItem struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// CoveragePoint records an observed surface (e.g. HTTP route, CLI check, event).
type CoveragePoint struct {
	Surface string `json:"surface"`
	ID      string `json:"id"`
}

// RunError explains why a run could not start.
type RunError struct {
	Kind        string     `json:"kind"` // config, undefined, sut, participant, capability
	Participant string     `json:"participant,omitempty"`
	Message     string     `json:"message"`
	Problems    []*Problem `json:"problems,omitempty"`
	Command     string     `json:"command,omitempty"`
	SUTLog      []string   `json:"sut_log,omitempty"`
}

// Problem is one undefined or ambiguous step, or one configuration error.
type Problem struct {
	Source  string   `json:"source"`
	Text    string   `json:"text,omitempty"`
	Message string   `json:"message"`
	Closest []string `json:"closest,omitempty"`
	Snippet string   `json:"snippet,omitempty"`
}

// Scenario is the result of one scenario.
type Scenario struct {
	Index      int      `json:"index"`
	Feature    string   `json:"feature"`
	Name       string   `json:"name"`
	URI        string   `json:"uri"`
	Line       int      `json:"line"`
	Example    bool     `json:"example,omitempty"` // a Scenario Outline row; line is the row's line
	Tags       []string `json:"tags,omitempty"`
	Status     string   `json:"status"`
	DurationMS int64    `json:"duration_ms"`
	Assertions int      `json:"assertions"`
	Timeline   string   `json:"timeline"`
	Artifacts  []string `json:"artifacts,omitempty"`
	Gaps       []string `json:"gaps,omitempty"`
	Steps      []*Step  `json:"steps"`
	// SUTLog holds the SUT output lines printed while the scenario ran.
	SUTLog []string `json:"sut_log,omitempty"`
}

// Step is the result of one step.
type Step struct {
	Keyword    string     `json:"keyword"`
	Text       string     `json:"text"`
	Line       int        `json:"line"`
	Status     string     `json:"status"`
	DurationMS int64      `json:"duration_ms"`
	Assertions int        `json:"assertions"`
	Pattern    string     `json:"pattern,omitempty"`
	Definition string     `json:"definition,omitempty"` // file:line of the step definition
	Error      *StepError `json:"error,omitempty"`
}

// StepError explains why a step failed.
type StepError struct {
	// Kind is "assertion" when an expectation did not match, "vacuous" when a
	// Then step or scenario checked nothing, and "error" when the step itself
	// could not run (bad expression, I/O, capability protocol error...).
	Kind         string           `json:"kind"`
	Message      string           `json:"message"`
	Action       string           `json:"action,omitempty"`
	ActionSource string           `json:"action_source,omitempty"`
	Mismatches   []match.Mismatch `json:"mismatches,omitempty"`
	Evidence     []EvidenceItem   `json:"evidence,omitempty"`
}

// Count fills the summary from the scenarios.
func (r *Report) Count() {
	r.Summary = Summary{Scenarios: len(r.Scenarios)}
	for _, s := range r.Scenarios {
		r.Summary.Assertions += s.Assertions
		switch s.Status {
		case Passed:
			r.Summary.Passed++
		case Failed:
			r.Summary.Failed++
		default:
			r.Summary.Skipped++
		}
	}
}

// FailedStep returns the step that failed, if any.
func (s *Scenario) FailedStep() *Step {
	for _, st := range s.Steps {
		if st.Status == Failed {
			return st
		}
	}
	return nil
}

// WriteJSON writes report.json.
func (r *Report) WriteJSON(path string) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

type junitSuites struct {
	XMLName  xml.Name     `xml:"testsuites"`
	Name     string       `xml:"name,attr"`
	Tests    int          `xml:"tests,attr"`
	Failures int          `xml:"failures,attr"`
	Skipped  int          `xml:"skipped,attr"`
	Time     string       `xml:"time,attr"`
	Suites   []junitSuite `xml:"testsuite"`
}

type junitSuite struct {
	Name     string      `xml:"name,attr"`
	Tests    int         `xml:"tests,attr"`
	Failures int         `xml:"failures,attr"`
	Skipped  int         `xml:"skipped,attr"`
	Time     string      `xml:"time,attr"`
	Cases    []junitCase `xml:"testcase"`
}

type junitCase struct {
	Name      string        `xml:"name,attr"`
	Classname string        `xml:"classname,attr"`
	File      string        `json:"-"                xml:"file,attr"`
	Line      int           `xml:"line,attr"`
	Time      string        `xml:"time,attr"`
	Failure   *junitFailure `xml:"failure,omitempty"`
	Skipped   *struct{}     `xml:"skipped,omitempty"`
}

type junitFailure struct {
	Message string `xml:"message,attr"`
	Type    string `xml:"type,attr"`
	Text    string `xml:",chardata"`
}

// WriteJUnit writes junit.xml, one test suite per feature file.
func (r *Report) WriteJUnit(path string, failureText func(*Scenario) string) error {
	out := junitSuites{Name: "rapide", Time: seconds(r.DurationMS)}
	index := map[string]int{}
	var durations []int64
	for _, s := range r.Scenarios {
		i, ok := index[s.URI]
		if !ok {
			i = len(out.Suites)
			index[s.URI] = i
			out.Suites = append(out.Suites, junitSuite{Name: s.Feature})
			durations = append(durations, 0)
		}
		suite := &out.Suites[i]
		durations[i] += s.DurationMS
		c := junitCase{Name: s.Name, Classname: s.Feature, File: s.URI, Line: s.Line, Time: seconds(s.DurationMS)}
		suite.Tests++
		out.Tests++
		switch s.Status {
		case Failed:
			suite.Failures++
			out.Failures++
			msg := "failed"
			typ := "assertion"
			if st := s.FailedStep(); st != nil && st.Error != nil {
				msg = firstLine(st.Error.Message)
				typ = st.Error.Kind
			}
			c.Failure = &junitFailure{Message: msg, Type: typ, Text: failureText(s)}
		case Skipped:
			suite.Skipped++
			out.Skipped++
			c.Skipped = &struct{}{}
		}
		suite.Cases = append(suite.Cases, c)
	}
	for i := range out.Suites {
		out.Suites[i].Time = seconds(durations[i])
	}
	data, err := xml.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append([]byte(xml.Header), append(data, '\n')...), 0o644)
}

func seconds(ms int64) string { return fmt.Sprintf("%.3f", float64(ms)/1000) }

func firstLine(s string) string {
	if before, _, ok := strings.Cut(s, "\n"); ok {
		return before
	}
	return s
}
