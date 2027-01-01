// Package actions implements the protocol-agnostic action registry and the
// universal observation/judgment execution loop (expect, within, for, save).
//
// Core actions and external capabilities share the exact same Spec contract:
// actions return structured observations and evidence; the kernel evaluates
// expectations, retries, quiet windows, and verdicts.
package actions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Carglass/rapide/internal/config"
	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/match"
)

// EvidenceItem is a protocol-agnostic key/value diagnostic shown on failure.
type EvidenceItem struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// Event is one structured entry written to a scenario's timeline.jsonl.
type Event struct {
	Kind string `json:"kind"`
	Data any    `json:"data"`
}

// Artifact is raw evidence persisted under the scenario's output directory.
type Artifact struct {
	Name      string
	MediaType string
	Data      []byte
}

// CoveragePoint records an observed surface (e.g. route, CLI check, event).
type CoveragePoint struct {
	Surface string `json:"surface"`
	ID      string `json:"id"`
}

// AssertionRecord captures one evaluated expectation for vacuity tracking and
// observation-perturbation proofs (rapide prove).
type AssertionRecord struct {
	Action       string
	ActionSource string
	Expected     any
	Actual       any
	// Optional raw expressions + binding mode so rapide prove can re-evaluate
	// self-referential expectations against perturbed observations.
	ValueRaw        any
	ExpectRaw       any
	Alias           string
	RebindOnlyAlias bool // true for expect.response (rebind alias + any name sharing its obs ID)
	Normalize       func(expected any) any
}

// RunContext carries scenario metadata and runtime addresses into actions and
// external capabilities.
type RunContext struct {
	RunID        string         `json:"run_id"`
	Seed         int64          `json:"seed"`
	UID          string         `json:"uid"`
	TraceID      string         `json:"trace_id"`
	Traceparent  string         `json:"traceparent"`
	Scenario     map[string]any `json:"scenario"`
	ProjectRoot  string         `json:"project_root"`
	RunDir       string         `json:"run_dir"`
	ScenarioDir  string         `json:"scenario_dir"`
	SUT          map[string]any `json:"sut,omitempty"`
	Participants map[string]any `json:"participants,omitempty"`
	Proxies      map[string]any `json:"proxies,omitempty"`
}

// Result is the observation envelope returned by any observing action or
// external capability. Capabilities return observations, never verdicts.
type Result struct {
	Observation        any
	Alias              string // optional scope alias (e.g. "response")
	Events             []Event
	Artifacts          []Artifact
	Evidence           []EvidenceItem
	Gaps               []string
	Coverage           []CoveragePoint
	SanitizeMismatches func(ms []match.Mismatch, obs any) []match.Mismatch
}

// ObserveError wraps an observation execution failure that may be retried when
// within: is set, carrying any partial evidence collected on the attempt.
type ObserveError struct {
	Err      error
	Evidence []EvidenceItem
}

func (e *ObserveError) Error() string { return e.Err.Error() }
func (e *ObserveError) Unwrap() error { return e.Err }

// Scenario is the protocol-agnostic kernel surface exposed to actions.
type Scenario interface {
	// Eval evaluates {{ }} templates in raw against the current scope.
	Eval(raw any) (any, error)
	// EvalWith evaluates {{ }} templates with additional temporary variables.
	EvalWith(raw any, extra map[string]any) (any, error)
	// Save assigns a value to a scenario variable path such as orders[name].
	Save(target string, value any) error
	// LastObservation returns the most recent observation and its evidence.
	LastObservation() (any, []EvidenceItem)
	// ObservationByAlias returns the most recent observation recorded under alias and its evidence.
	ObservationByAlias(alias string) (any, []EvidenceItem)
	// SetLastObservation stores the latest observation, evidence, optional alias, and optional sanitizer.
	SetLastObservation(obs any, evidence []EvidenceItem, alias string, sanitize func([]match.Mismatch, any) []match.Mismatch)
	// SanitizeMismatches runs active observation sanitizers over mismatches before reporting.
	SanitizeMismatches(ms []match.Mismatch, obs any) []match.Mismatch
	// Record adds a structured entry to the scenario's timeline.
	Record(kind string, data any)
	// Attach writes a raw artifact under the scenario's output folder and returns its path relative to runDir.
	Attach(name, mediaType string, data []byte) (string, error)
	// RecordAssertion records an evaluated expectation for vacuity checks and rapide prove.
	RecordAssertion(rec AssertionRecord)
	// AddGap records an explicit evidence gap reported by an observer.
	AddGap(msg string)
	// AddCoverage records an observed surface point.
	AddCoverage(surface, id string)
	// Context returns run/scenario correlation metadata and participant addresses.
	Context() RunContext
}

// ExpectationError is an expectation the system under test did not meet (or a vacuity violation).
type ExpectationError struct {
	Kind       string // "assertion" (default) or "vacuous"
	Message    string
	Mismatches []match.Mismatch
	Evidence   []EvidenceItem
}

func (f *ExpectationError) Error() string {
	if len(f.Mismatches) == 0 {
		return f.Message
	}
	return f.Message + "\n" + match.Summary(f.Mismatches)
}

// ParamSpec describes one action parameter for validation and self-documentation.
type ParamSpec struct {
	Name        string `json:"name"`
	Type        string `json:"type"` // string, int, number, bool, object, array, duration, any
	Required    bool   `json:"required,omitempty"`
	Description string `json:"description,omitempty"`
}

// Spec describes an action: its metadata, parameters, and execution function.
type Spec struct {
	Name               string                                                                         `json:"name"`
	Source             string                                                                         `json:"source"` // "core", "bundled", or capability name
	Description        string                                                                         `json:"description,omitempty"`
	Params             []ParamSpec                                                                    `json:"params,omitempty"` // nil with Freeform=true accepts any key
	Freeform           bool                                                                           `json:"freeform,omitempty"`
	Returns            string                                                                         `json:"returns,omitempty"`
	Observes           bool                                                                           `json:"observes,omitempty"`
	Validate           func(params map[string]any) error                                              `json:"-"`
	ValidateExpect     func(raw any) error                                                            `json:"-"`
	Normalize          func(expected any) any                                                         `json:"-"`
	SanitizeMismatches func(ms []match.Mismatch, obs any) []match.Mismatch                            `json:"-"`
	Observe            func(ctx context.Context, sc Scenario, params map[string]any) (*Result, error) `json:"-"`
	Run                func(ctx context.Context, sc Scenario, params map[string]any) error            `json:"-"`
}

// UniversalModifiers are accepted on every observing action (built-in or capability).
func UniversalModifiers() []ParamSpec {
	return []ParamSpec{
		{Name: "expect", Type: "any", Description: "Expected observation (JSON subset + CEL matchers); evaluated by the kernel"},
		{Name: "within", Type: "duration", Description: "Retry until expect matches or deadline elapses (requires expect)"},
		{Name: "for", Type: "duration", Description: "Quiet window: observation must stay matching for this duration (requires expect)"},
		{Name: "save", Type: "object", Description: "Map of scenario targets to CEL templates (observation is in scope)"},
	}
}

// IsSensitiveHeader reports whether an HTTP header name carries credentials
// or session secrets that must be redacted in evidence, logs, and promotions.
func IsSensitiveHeader(name string) bool {
	switch strings.ToLower(name) {
	case "authorization", "proxy-authorization", "cookie", "set-cookie", "x-api-key", "api-key", "x-auth-token", "x-access-token":
		return true
	default:
		return false
	}
}

// IsUniversalModifier reports whether name is reserved for kernel modifiers.
func IsUniversalModifier(name string) bool {
	switch name {
	case "expect", "within", "for", "save":
		return true
	default:
		return false
	}
}

// Registry holds all actions available for a run (core, bundled, and project capabilities).
type Registry struct {
	specs       map[string]*Spec
	unavailable map[string]bool // capabilities that failed to load
}

// NewRegistry returns a Registry pre-populated with core and bundled actions.
func NewRegistry() *Registry {
	r := &Registry{specs: map[string]*Spec{}}
	for _, s := range slices.Concat(coreSpecs(), httpSpecs()) {
		r.specs[s.Name] = s
	}
	return r
}

// Register adds an action (e.g. from a project capability) to the registry.
func (r *Registry) Register(s *Spec) error {
	if _, exists := r.specs[s.Name]; exists {
		return fmt.Errorf("action %q is already registered", s.Name)
	}
	r.specs[s.Name] = s
	return nil
}

// Lookup returns the action with this name.
func (r *Registry) Lookup(name string) (*Spec, bool) {
	s, ok := r.specs[name]
	return s, ok
}

// Names lists every action in the registry, sorted.
func (r *Registry) Names() []string {
	out := make([]string, 0, len(r.specs))
	for n := range r.specs {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Specs returns every action spec in sorted name order.
func (r *Registry) Specs() []*Spec {
	names := r.Names()
	out := make([]*Spec, len(names))
	for i, n := range names {
		out[i] = r.specs[n]
	}
	return out
}

// MarkUnavailable records that a capability failed to load, so its actions are
// unknowable rather than unknown.
func (r *Registry) MarkUnavailable(capability string) {
	if r.unavailable == nil {
		r.unavailable = map[string]bool{}
	}
	r.unavailable[capability] = true
}

// Validate checks every action of every step definition before anything runs.
// It skips the actions of capabilities that failed to load: that failure is
// already reported once, and repeating it per use would bury it.
func (r *Registry) Validate(cfg *config.Config) config.Errors {
	var errs config.Errors
	for _, def := range cfg.Steps {
		for _, a := range def.Actions {
			if owner, _, ok := strings.Cut(a.Name, "."); ok && r.unavailable[owner] {
				continue
			}
			if err := r.ValidateAction(a); err != nil {
				errs = append(errs, &config.Error{Source: a.Source, Msg: err.Error()})
			}
		}
	}
	return errs
}

// ValidateAction checks one action's name, parameters, literal types, and universal modifiers.
func (r *Registry) ValidateAction(a *config.Action) error {
	spec, ok := r.specs[a.Name]
	if !ok {
		return fmt.Errorf("unknown action %q (available: %s)", a.Name, strings.Join(r.Names(), ", "))
	}
	params, ok := a.Params.(map[string]any)
	if !ok {
		return fmt.Errorf("%s takes a map of parameters", a.Name)
	}
	if !spec.Freeform {
		allowed := make([]string, 0, len(spec.Params)+4)
		allowedSet := map[string]bool{}
		paramSpecs := map[string]ParamSpec{}
		for _, p := range spec.Params {
			allowed = append(allowed, p.Name)
			allowedSet[p.Name] = true
			paramSpecs[p.Name] = p
		}
		if spec.Observes {
			for _, m := range UniversalModifiers() {
				if !allowedSet[m.Name] {
					allowed = append(allowed, m.Name)
					allowedSet[m.Name] = true
				}
			}
		}
		for k := range params {
			if !allowedSet[k] {
				return fmt.Errorf("%s: unknown parameter %q (expected one of: %s)", a.Name, k, strings.Join(allowed, ", "))
			}
		}
		for _, p := range spec.Params {
			val, present := params[p.Name]
			if p.Required && !present {
				return fmt.Errorf("%s: %s is required", a.Name, p.Name)
			}
			if present {
				if err := validateLiteralType(p, val); err != nil {
					return fmt.Errorf("%s: %w", a.Name, err)
				}
			}
		}
	}
	if spec.Observes {
		if err := validateObserveModifiers(a.Name, spec, params); err != nil {
			return err
		}
	}
	if spec.Validate != nil {
		if err := spec.Validate(params); err != nil {
			return fmt.Errorf("%s: %w", a.Name, err)
		}
	}
	return nil
}

func validateObserveModifiers(name string, spec *Spec, params map[string]any) error {
	if _, hasWithin := params["within"]; hasWithin {
		if _, hasExpect := params["expect"]; !hasExpect {
			return fmt.Errorf("%s: within repeats the observation until expect passes, so it needs expect", name)
		}
	}
	if _, hasFor := params["for"]; hasFor {
		if _, hasExpect := params["expect"]; !hasExpect {
			return fmt.Errorf("%s: for holds a quiet window until expect stays passing, so it needs expect", name)
		}
	}
	if err := literalDuration("within", params["within"]); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := literalDuration("for", params["for"]); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := validateNonEmptyExpect(params["expect"]); err != nil {
		return fmt.Errorf("%s: expect: %w", name, err)
	}
	if spec.ValidateExpect != nil {
		if err := spec.ValidateExpect(params["expect"]); err != nil {
			return fmt.Errorf("%s: expect: %w", name, err)
		}
	}
	if s, ok := params["save"]; ok {
		if _, ok := s.(map[string]any); !ok {
			return fmt.Errorf("%s: save maps variable names to values, e.g. save: { item: \"{{ observation }}\" }", name)
		}
	}
	return nil
}

func validateNonEmptyExpect(raw any) error {
	if m, ok := raw.(map[string]any); ok && len(m) == 0 {
		return errors.New("empty map {} matches everything; specify at least one field to verify")
	}
	return nil
}

// ValidateValueType checks an already-evaluated value against a ParamSpec's
// declared type (used for runtime enforcement of evaluated templates).
func ValidateValueType(p ParamSpec, val any) error {
	if p.Type == "" || p.Type == "any" {
		return nil
	}
	if val == nil {
		if p.Required {
			return fmt.Errorf("%s must be %s, got null", p.Name, p.Type)
		}
		return nil
	}
	switch p.Type {
	case "string":
		if _, ok := val.(string); !ok {
			return fmt.Errorf("%s must be a string, got %s", p.Name, match.Format(val))
		}
	case "int":
		switch val.(type) {
		case int, int64:
		default:
			return fmt.Errorf("%s must be an integer, got %s", p.Name, match.Format(val))
		}
	case "number":
		if _, ok := match.Number(val); !ok {
			return fmt.Errorf("%s must be a number, got %s", p.Name, match.Format(val))
		}
	case "bool":
		if _, ok := val.(bool); !ok {
			return fmt.Errorf("%s must be a boolean, got %s", p.Name, match.Format(val))
		}
	case "object":
		if _, ok := val.(map[string]any); !ok {
			return fmt.Errorf("%s must be a map, got %s", p.Name, match.Format(val))
		}
	case "array":
		if _, ok := val.([]any); !ok {
			return fmt.Errorf("%s must be a list, got %s", p.Name, match.Format(val))
		}
	case "duration":
		s, ok := val.(string)
		if !ok {
			return fmt.Errorf("%s must be a duration such as 2s", p.Name)
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("%s: %w (use a duration such as 2s)", p.Name, err)
		}
		if d < 0 {
			return fmt.Errorf("%s must be non-negative, got %s", p.Name, s)
		}
		return nil
	}
	return nil
}

func validateLiteralType(p ParamSpec, val any) error {
	if p.Type == "" || p.Type == "any" {
		return nil
	}
	if val == nil {
		if p.Required {
			return fmt.Errorf("%s must be %s, got null", p.Name, p.Type)
		}
		return nil
	}
	if s, ok := val.(string); ok && expr.HasTemplate(s) {
		return nil
	}
	return ValidateValueType(p, val)
}

// Run executes one action through the kernel's universal execution engine.
func (r *Registry) Run(ctx context.Context, sc Scenario, a *config.Action) error {
	spec, ok := r.specs[a.Name]
	if !ok {
		return fmt.Errorf("unknown action %q", a.Name)
	}
	params, _ := a.Params.(map[string]any)
	if spec.Observes && spec.Observe != nil {
		return runObserve(ctx, sc, spec, a.Source, params)
	}
	return spec.Run(ctx, sc, params)
}

func runObserve(ctx context.Context, sc Scenario, spec *Spec, source string, params map[string]any) error {
	within, err := duration(sc, params["within"], 0)
	if err != nil {
		return fmt.Errorf("within: %w", err)
	}
	quiet, err := duration(sc, params["for"], 0)
	if err != nil {
		return fmt.Errorf("for: %w", err)
	}
	expectRaw, hasExpect := params["expect"]
	actionParams := stripModifiers(params)

	deadline := time.Now().Add(within)
	interval := 50 * time.Millisecond
	var matchSince time.Time
	var lastResult *Result
	var lastEvalResult *Result
	var lastMismatches []match.Mismatch
	var lastExpected any
	var lastEvaluated bool
	var minObsDur time.Duration
	var hasObsDur bool
	var finalCheck bool

	for attempt := 1; ; attempt++ {
		attemptCtx := ctx
		var cancelAttempt context.CancelFunc
		// within bounds the time to reach a match; once a match is achieved and
		// we are holding a for: quiet window, do not cut off the quiet window.
		enforcingWithin := within > 0 && matchSince.IsZero()
		if enforcingWithin {
			attemptCtx, cancelAttempt = context.WithDeadline(ctx, deadline)
		}
		obsStart := time.Now()
		res, obsErr := spec.Observe(attemptCtx, sc, actionParams)
		obsDur := time.Since(obsStart)
		if obsErr == nil {
			if !hasObsDur || obsDur < minObsDur {
				minObsDur = obsDur
				hasObsDur = true
			}
		}
		attemptExpired := enforcingWithin && ctx.Err() == nil && attemptCtx.Err() == context.DeadlineExceeded
		if cancelAttempt != nil {
			cancelAttempt()
		}
		if res != nil {
			lastResult = res
			recordEvents(sc, res)
		}

		var mismatches []match.Mismatch
		var evaluatedExpected any
		var evaluated bool
		late := attemptExpired && obsErr == nil && time.Now().After(deadline)
		switch {
		case obsErr == nil && !late:
			if res == nil {
				res = &Result{}
				lastResult = res
			}
			sanitizer := res.SanitizeMismatches
			if sanitizer == nil {
				sanitizer = spec.SanitizeMismatches
			}
			sc.SetLastObservation(res.Observation, res.Evidence, res.Alias, sanitizer)
			if hasExpect {
				expected, evalErr := evalAndValidateExpect(sc, spec, expectRaw, res)
				if evalErr != nil {
					return evalErr
				}
				evaluatedExpected = expected
				evaluated = true
				mismatches = match.Match("$", expected, res.Observation)
				if len(mismatches) > 0 {
					mismatches = sc.SanitizeMismatches(mismatches, res.Observation)
				}
			}

			if len(mismatches) == 0 {
				// Clear any stale mismatch state once a real match occurs so a
				// later quiet-window transport error can never masquerade as an
				// old assertion mismatch.
				lastEvaluated = false
				lastMismatches = nil
				lastExpected = nil
				lastEvalResult = nil
				if quiet > 0 {
					if matchSince.IsZero() {
						matchSince = time.Now()
					}
					if elapsed := time.Since(matchSince); elapsed < quiet {
						rem := quiet - elapsed
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-time.After(min(interval, rem)):
						}
						interval = min(interval*3/2, 250*time.Millisecond)
						continue
					}
				}
				recordFinalMetadata(sc, res)
				if evaluated {
					sc.RecordAssertion(AssertionRecord{
						Action:       spec.Name,
						ActionSource: source,
						Expected:     evaluatedExpected,
						Actual:       res.Observation,
						ExpectRaw:    expectRaw,
						Alias:        res.Alias,
						Normalize:    spec.Normalize,
					})
				}
				if save, ok := params["save"].(map[string]any); ok {
					return saveAllWith(sc, save, obsScope(res.Observation, res.Alias))
				}
				return nil
			}
			lastEvalResult = res
			lastMismatches = mismatches
			lastExpected = evaluatedExpected
			lastEvaluated = evaluated
			// Mismatch breaks any active quiet window.
			if !matchSince.IsZero() && within == 0 {
				recordFinalMetadata(sc, res)
				if evaluated {
					sc.RecordAssertion(AssertionRecord{
						Action:       spec.Name,
						ActionSource: source,
						Expected:     evaluatedExpected,
						Actual:       res.Observation,
						ExpectRaw:    expectRaw,
						Alias:        res.Alias,
						Normalize:    spec.Normalize,
					})
				}
				return &ExpectationError{
					Kind:       "assertion",
					Message:    fmt.Sprintf("expectation did not hold for %s (failed on attempt %d)", quiet, attempt),
					Mismatches: mismatches,
					Evidence:   res.Evidence,
				}
			}
			matchSince = time.Time{}
		case obsErr != nil:
			// Only reclassify as a deadline timeout when Observe itself failed due
			// to the deadline, never masking a fatal capability protocol violation
			// or a genuine transport/retryable error near the deadline.
			var oe *ObserveError
			isObserveErr := errors.As(obsErr, &oe)
			isDeadlineErr := errors.Is(obsErr, context.DeadlineExceeded)
			if attemptExpired && isDeadlineErr {
				var ev []EvidenceItem
				if isObserveErr && oe != nil {
					ev = oe.Evidence
				}
				obsErr = &ObserveError{Err: fmt.Errorf("observation exceeded within deadline of %s", within), Evidence: ev}
				isObserveErr = true
			}
			if !isObserveErr {
				recordFinalMetadata(sc, lastResult)
				return obsErr
			}
			// A genuine (non-deadline) observation error supersedes any older mismatch.
			if !attemptExpired || !isDeadlineErr {
				lastEvaluated = false
				lastMismatches = nil
				lastExpected = nil
				lastEvalResult = nil
			}
			matchSince = time.Time{}
		case late:
			obsErr = &ObserveError{Err: fmt.Errorf("observation exceeded within deadline of %s", within)}
			matchSince = time.Time{}
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}
		if within > 0 && !finalCheck {
			rem := time.Until(deadline)
			headroom := min(minObsDur/4, 25*time.Millisecond) + 5*time.Millisecond
			budget := max(minObsDur+headroom, 10*time.Millisecond)
			if rem >= budget {
				if interval+budget <= rem {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(interval):
					}
					interval = min(interval*3/2, 500*time.Millisecond)
					remAfter := time.Until(deadline)
					if remAfter >= budget {
						continue
					}
					if remAfter >= minObsDur+5*time.Millisecond {
						finalCheck = true
						continue
					}
				} else {
					// Schedule at most one final attempt with enough headroom for the
					// observer to finish without being killed mid-call.
					sleep := rem - budget
					if sleep > 0 {
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-time.After(sleep):
						}
					}
					finalCheck = true
					if time.Now().Before(deadline) {
						continue
					}
				}
			} else if attempt == 1 && rem > 10*time.Millisecond {
				// Cold first attempt exceeded half the window; give a warm retry a chance.
				sleep := min(interval, rem/4)
				if sleep > 0 {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(sleep):
					}
				}
				interval = min(interval*3/2, 500*time.Millisecond)
				if time.Now().Before(deadline) {
					continue
				}
			}
		}

		finalRes := lastResult
		// Only restore an earlier mismatch when the final attempt was cut short
		// by our own within: deadline (never when a real transport/crash error occurred).
		if !evaluated && lastEvaluated && (attemptExpired || late) {
			evaluated = true
			evaluatedExpected = lastExpected
			mismatches = lastMismatches
			finalRes = lastEvalResult
			obsErr = nil
		}
		recordFinalMetadata(sc, finalRes)
		if evaluated && finalRes != nil {
			sc.RecordAssertion(AssertionRecord{
				Action:       spec.Name,
				ActionSource: source,
				Expected:     evaluatedExpected,
				Actual:       finalRes.Observation,
				ExpectRaw:    expectRaw,
				Alias:        finalRes.Alias,
				Normalize:    spec.Normalize,
			})
		}

		var ev []EvidenceItem
		if finalRes != nil {
			ev = finalRes.Evidence
		}
		kind := "assertion"
		msg := "observation did not match"
		if obsErr != nil {
			kind = "error"
			var oe *ObserveError
			if errors.As(obsErr, &oe) && len(oe.Evidence) > 0 {
				ev = oe.Evidence
			}
			msg = obsErr.Error()
		}
		if within > 0 {
			msg = fmt.Sprintf("%s, still after %s (%d attempts)", msg, within, attempt)
		}
		return &ExpectationError{Kind: kind, Message: msg, Mismatches: mismatches, Evidence: ev}
	}
}

func evalAndValidateExpect(sc Scenario, spec *Spec, expectRaw any, res *Result) (any, error) {
	extra := obsScope(res.Observation, res.Alias)
	expected, err := sc.EvalWith(expectRaw, extra)
	if err != nil {
		return nil, err
	}
	if spec.Normalize != nil {
		expected = spec.Normalize(expected)
	}
	if err := validateNonEmptyExpect(expected); err != nil {
		return nil, fmt.Errorf("%s: expect: %w", spec.Name, err)
	}
	if spec.ValidateExpect != nil {
		if err := spec.ValidateExpect(expected); err != nil {
			return nil, fmt.Errorf("%s: expect: %w", spec.Name, err)
		}
	}
	return expected, nil
}

func recordEvents(sc Scenario, res *Result) {
	if res == nil {
		return
	}
	for _, ev := range res.Events {
		sc.Record(ev.Kind, ev.Data)
	}
}

// recordFinalMetadata persists artifacts, gaps, and coverage once on the
// concluding attempt so polling loops do not duplicate them on every retry.
func recordFinalMetadata(sc Scenario, res *Result) {
	if res == nil {
		return
	}
	for _, art := range res.Artifacts {
		rel, err := sc.Attach(art.Name, art.MediaType, art.Data)
		if err != nil {
			gap := fmt.Sprintf("could not persist artifact %q: %v", art.Name, err)
			sc.AddGap(gap)
			sc.Record("evidence_gap", map[string]any{"message": gap})
			continue
		}
		sc.Record("artifact", map[string]any{"name": art.Name, "media_type": art.MediaType, "path": rel, "bytes": len(art.Data)})
	}
	for _, g := range res.Gaps {
		if strings.TrimSpace(g) != "" {
			sc.AddGap(g)
			sc.Record("evidence_gap", map[string]any{"message": g})
		}
	}
	for _, c := range res.Coverage {
		if c.Surface != "" && c.ID != "" {
			sc.AddCoverage(c.Surface, c.ID)
		}
	}
}

func obsScope(obs any, alias string) map[string]any {
	extra := map[string]any{"observation": obs}
	if alias != "" {
		extra[alias] = obs
	}
	return extra
}

func stripModifiers(p map[string]any) map[string]any {
	out := make(map[string]any, len(p))
	for k, v := range p {
		if IsUniversalModifier(k) {
			continue
		}
		out[k] = v
	}
	return out
}

func coreSpecs() []*Spec {
	return []*Spec{
		{
			Name:        "set",
			Source:      "core",
			Description: "Assign scenario variables using CEL templates",
			Freeform:    true,
			Run: func(_ context.Context, sc Scenario, params map[string]any) error {
				return saveAllWith(sc, params, nil)
			},
		},
		{
			Name:        "expect.value",
			Source:      "core",
			Description: "Check any evaluated value against a subset/matcher expectation",
			Params: []ParamSpec{
				{Name: "value", Type: "any", Required: true, Description: "Value or CEL expression to check"},
				{Name: "matches", Type: "any", Required: true, Description: "Expected value, subset map, or CEL matcher"},
			},
			Validate: func(p map[string]any) error {
				return validateNonEmptyExpect(p["matches"])
			},
			Run: func(_ context.Context, sc Scenario, p map[string]any) error {
				actual, err := sc.Eval(p["value"])
				if err != nil {
					return err
				}
				expected, err := sc.Eval(p["matches"])
				if err != nil {
					return err
				}
				if err := validateNonEmptyExpect(expected); err != nil {
					return fmt.Errorf("expect.value: matches: %w", err)
				}
				sc.RecordAssertion(AssertionRecord{
					Action:    "expect.value",
					Expected:  expected,
					Actual:    actual,
					ValueRaw:  p["value"],
					ExpectRaw: p["matches"],
				})
				if ms := match.Match("$", expected, actual); len(ms) > 0 {
					ms = sc.SanitizeMismatches(ms, actual)
					return &ExpectationError{Kind: "assertion", Message: "value did not match", Mismatches: ms}
				}
				return nil
			},
		},
		{
			Name:        "expect.last",
			Source:      "core",
			Description: "Check the most recent observation returned by any action or capability",
			Params: []ParamSpec{
				{Name: "matches", Type: "any", Required: true, Description: "Expected value, subset map, or CEL matcher"},
			},
			Validate: func(p map[string]any) error {
				return validateNonEmptyExpect(p["matches"])
			},
			Run: func(_ context.Context, sc Scenario, p map[string]any) error {
				obs, ev := sc.LastObservation()
				if obs == nil {
					return errors.New("there is no observation to check yet: expect.last checks the most recent observing action")
				}
				expected, err := sc.Eval(p["matches"])
				if err != nil {
					return err
				}
				if err := validateNonEmptyExpect(expected); err != nil {
					return fmt.Errorf("expect.last: matches: %w", err)
				}
				sc.RecordAssertion(AssertionRecord{
					Action:    "expect.last",
					Expected:  expected,
					Actual:    obs,
					ExpectRaw: p["matches"],
				})
				if ms := match.Match("$", expected, obs); len(ms) > 0 {
					ms = sc.SanitizeMismatches(ms, obs)
					return &ExpectationError{Kind: "assertion", Message: "observation did not match", Mismatches: ms, Evidence: ev}
				}
				return nil
			},
		},
	}
}

func saveAllWith(sc Scenario, targets map[string]any, extra map[string]any) error {
	keys := make([]string, 0, len(targets))
	for k := range targets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		var v any
		var err error
		if len(extra) > 0 {
			v, err = sc.EvalWith(targets[k], extra)
		} else {
			v, err = sc.Eval(targets[k])
		}
		if err != nil {
			return err
		}
		if err := sc.Save(k, v); err != nil {
			return err
		}
	}
	return nil
}

// duration reads a non-negative duration parameter that may be a template.
func duration(sc Scenario, raw any, def time.Duration) (time.Duration, error) {
	if raw == nil {
		return def, nil
	}
	v, err := sc.Eval(raw)
	if err != nil {
		return 0, err
	}
	s, ok := v.(string)
	if !ok {
		return 0, fmt.Errorf("expected a duration such as 2s, got %s", match.Format(v))
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("duration must be non-negative, got %s", s)
	}
	return d, nil
}

// literalDuration validates a non-negative duration written without a template.
func literalDuration(name string, raw any) error {
	if raw == nil {
		return nil
	}
	s, ok := raw.(string)
	if !ok {
		return fmt.Errorf("%s must be a duration such as 2s", name)
	}
	if expr.HasTemplate(s) {
		return nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("%s: %w (use a duration such as 2s)", name, err)
	}
	if d < 0 {
		return fmt.Errorf("%s must be non-negative, got %s", name, s)
	}
	return nil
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
		return nil, errors.New("unexpected data after the JSON value")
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

// Redact keeps the start of a long credential so evidence shows which one
// was used without disclosing it. Only splits an auth scheme prefix when the
// first word contains no '=' or ';' (so Cookie and Set-Cookie values are
// redacted from the start rather than treating the first cookie as a scheme).
func Redact(v string) string {
	scheme, token, found := strings.Cut(v, " ")
	if !found || strings.ContainsAny(scheme, "=;") {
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

func contains(list []string, s string) bool {
	return slices.Contains(list, s)
}
