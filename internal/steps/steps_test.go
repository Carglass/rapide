package steps_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/Carglass/rapide/internal/config"
	"github.com/Carglass/rapide/internal/steps"
)

func registry(t *testing.T, defs ...*config.StepDef) *steps.Registry {
	t.Helper()
	r, err := steps.New(&config.Config{
		Types: []*config.ParamType{{Name: "role", Regexp: "nurse|physician", Source: "t:1"}},
		Steps: defs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestArgumentsAreNamedAndTyped(t *testing.T) {
	t.Parallel()
	r := registry(t, &config.StepDef{Pattern: "the {role} orders {int} {string} at {float}", Params: []string{"role", "qty", "sku", "price"}})
	m, err := r.Find(`the nurse orders 3 "book" at 1.5`)
	if err != nil {
		t.Fatal(err)
	}
	if m.Args["role"] != "nurse" || m.Args["qty"] != int64(3) || m.Args["sku"] != "book" || m.Args["price"] != 1.5 {
		t.Fatalf("args %#v", m.Args)
	}
}

func TestProjectStepsWinOverBuiltins(t *testing.T) {
	t.Parallel()
	r := registry(t,
		&config.StepDef{Pattern: "the response status is {int}", Params: []string{"s"}, Source: "builtin:1", Builtin: true},
		&config.StepDef{Pattern: "the response status is {int}", Params: []string{"s"}, Source: "rapide.yaml:3"},
	)
	m, err := r.Find("the response status is 200")
	if err != nil || m.Def.Source != "rapide.yaml:3" {
		t.Fatalf("got %v, %v", m, err)
	}
}

func TestAmbiguousAndUndefined(t *testing.T) {
	t.Parallel()
	r := registry(t,
		&config.StepDef{Pattern: "{string} pays", Params: []string{"who"}, Source: "a:1"},
		&config.StepDef{Pattern: "{word} pays", Params: []string{"who"}, Source: "a:2"},
		&config.StepDef{Pattern: "the order is confirmed eventually", Source: "a:3"},
	)
	_, err := r.Find(`"Ada" pays`)
	var amb *steps.AmbiguousError
	if !errors.As(err, &amb) || len(amb.Defs) != 2 {
		t.Fatalf("want ambiguous, got %v", err)
	}
	_, err = r.Find("the order is confirmed")
	var u *steps.UndefinedError
	if !errors.As(err, &u) || len(u.Closest) == 0 || u.Closest[0].Source != "a:3" {
		t.Fatalf("want undefined with a suggestion, got %#v", err)
	}
	if !strings.Contains(u.Snippet, "- step: 'the order is confirmed'") {
		t.Fatalf("snippet %q", u.Snippet)
	}
}

func TestParamsMustNameEveryPlaceholder(t *testing.T) {
	t.Parallel()
	_, err := steps.New(&config.Config{Steps: []*config.StepDef{{Pattern: "{int}{string} and \\{literal}", Source: "a:1"}}})
	if err == nil || !strings.Contains(err.Error(), "has 2 placeholder(s) but params names 0") {
		t.Fatalf("got %v", err)
	}
}
