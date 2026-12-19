// Package actions implements the built-in operations that steps run.
package actions

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Carglass/rapide/internal/config"
	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/match"
)

// Scenario is what an action can see and change while it runs.
type Scenario interface {
	// Eval evaluates the {{ }} templates in raw in the current scope.
	Eval(raw any) (any, error)
	// Save assigns a value to a scenario variable path such as orders[name].
	Save(target string, value any) error
	// Response is the last HTTP response, or nil.
	Response() *Response
	SetResponse(*Response)
	// SUTURL is the base URL of the system under test.
	SUTURL() string
	// Record adds an entry to the scenario's timeline.
	Record(kind string, data any)
}

// Failure is an expectation the system under test did not meet.
type Failure struct {
	Message    string
	Mismatches []match.Mismatch
	Exchange   *Exchange
}

func (f *Failure) Error() string {
	if len(f.Mismatches) == 0 {
		return f.Message
	}
	return f.Message + "\n" + match.Summary(f.Mismatches)
}

// Spec describes an action: its parameters and how it runs.
type Spec struct {
	Name string
	// Keys lists the parameters the action accepts; nil accepts any key.
	Keys     []string
	Validate func(params map[string]any) error
	Run      func(ctx context.Context, sc Scenario, params map[string]any) error
}

var registry = map[string]*Spec{}

func register(s *Spec) { registry[s.Name] = s }

// Lookup returns the action with this name.
func Lookup(name string) (*Spec, bool) {
	s, ok := registry[name]
	return s, ok
}

// Names lists every action, sorted.
func Names() []string {
	out := make([]string, 0, len(registry))
	for n := range registry {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Validate checks every action of every step definition before anything runs.
func Validate(cfg *config.Config) config.Errors {
	var errs config.Errors
	for _, def := range cfg.Steps {
		for _, a := range def.Actions {
			if err := ValidateAction(a); err != nil {
				errs = append(errs, &config.Error{Source: a.Source, Msg: err.Error()})
			}
		}
	}
	return errs
}

// ValidateAction checks one action's name and parameters.
func ValidateAction(a *config.Action) error {
	spec, ok := registry[a.Name]
	if !ok {
		return fmt.Errorf("unknown action %q (available: %s)", a.Name, strings.Join(Names(), ", "))
	}
	params, ok := a.Params.(map[string]any)
	if !ok {
		return fmt.Errorf("%s takes a map of parameters", a.Name)
	}
	if spec.Keys != nil {
		for k := range params {
			if !contains(spec.Keys, k) {
				return fmt.Errorf("%s: unknown parameter %q (expected one of: %s)", a.Name, k, strings.Join(spec.Keys, ", "))
			}
		}
	}
	if spec.Validate != nil {
		if err := spec.Validate(params); err != nil {
			return fmt.Errorf("%s: %w", a.Name, err)
		}
	}
	return nil
}

// Run runs one action.
func Run(ctx context.Context, sc Scenario, a *config.Action) error {
	spec, ok := registry[a.Name]
	if !ok {
		return fmt.Errorf("unknown action %q", a.Name)
	}
	params, _ := a.Params.(map[string]any)
	return spec.Run(ctx, sc, params)
}

func init() {
	register(&Spec{
		Name: "set",
		Run: func(_ context.Context, sc Scenario, params map[string]any) error {
			return saveAll(sc, params)
		},
	})
	register(&Spec{
		Name: "expect.value",
		Keys: []string{"value", "matches"},
		Validate: func(p map[string]any) error {
			if _, ok := p["value"]; !ok {
				return fmt.Errorf("value is required")
			}
			if _, ok := p["matches"]; !ok {
				return fmt.Errorf("matches is required")
			}
			return nil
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
			if ms := match.Match("$", expected, actual); len(ms) > 0 {
				return &Failure{Message: "value did not match", Mismatches: ms}
			}
			return nil
		},
	})
}

// saveAll evaluates each value and saves it to its target, in target order.
func saveAll(sc Scenario, targets map[string]any) error {
	keys := make([]string, 0, len(targets))
	for k := range targets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v, err := sc.Eval(targets[k])
		if err != nil {
			return err
		}
		if err := sc.Save(k, v); err != nil {
			return err
		}
	}
	return nil
}

// duration reads a duration parameter that may be a template.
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
	return time.ParseDuration(s)
}

// literalDuration validates a duration written without a template.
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
	if _, err := time.ParseDuration(s); err != nil {
		return fmt.Errorf("%s: %v (use a duration such as 2s)", name, err)
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
