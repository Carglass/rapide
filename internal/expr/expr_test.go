package expr_test

import (
	"math"
	"regexp"
	"strings"
	"testing"

	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/match"
)

func eval(t *testing.T, tmpl any, scope expr.Scope) any {
	t.Helper()
	e, err := expr.New()
	if err != nil {
		t.Fatal(err)
	}
	v, err := e.Eval(tmpl, scope)
	if err != nil {
		t.Fatalf("Eval(%v): %v", tmpl, err)
	}
	return v
}

func TestTemplates(t *testing.T) {
	t.Parallel()
	scope := expr.Scope{
		"name":     "Ada",
		"qty":      int64(3),
		"patients": map[string]any{"Ada": "p-1"},
		"vars":     map[string]any{"tokens": map[string]any{"nurse": "dev-moreau"}},
	}
	cases := []struct {
		in   any
		want any
	}{
		{"plain text", "plain text"},
		{"{{ qty }}", int64(3)},            // a lone expression keeps its type
		{"{{ qty * 2 }} items", "6 items"}, // interpolation renders text
		{"/v1/patients/{{ patients[name] }}/chart", "/v1/patients/p-1/chart"},
		{"{{ vars.tokens['nurse'] }}", "dev-moreau"},
		{"{{ {'a': {'b': 1}} }}", map[string]any{"a": map[string]any{"b": int64(1)}}},
		{"{{ name + '}}' }}", "Ada}}"},
		{map[string]any{"who": "{{ name }}", "list": []any{"{{ qty }}"}}, map[string]any{"who": "Ada", "list": []any{int64(3)}}},
		{"{{ name.lowerAscii() }}", "ada"},
		{"{{ patients.?Grace.orValue('none') }}", "none"},
	}
	for _, c := range cases {
		got := eval(t, c.in, scope)
		if match.Format(got) != match.Format(c.want) {
			t.Errorf("%v: got %s, want %s", c.in, match.Format(got), match.Format(c.want))
		}
	}
}

func TestUndeclaredVariableListsScope(t *testing.T) {
	t.Parallel()
	e, _ := expr.New()
	_, err := e.Eval("{{ patient }}", expr.Scope{"patients": map[string]any{}})
	if err == nil || !strings.Contains(err.Error(), "variables in scope: patients") {
		t.Fatalf("got %v", err)
	}
}

func TestMatchers(t *testing.T) {
	t.Parallel()
	scope := expr.Scope{"limit": int64(10)}
	cases := []struct {
		expected string
		actual   any
		present  bool
		ok       bool
	}{
		{"{{ any() }}", nil, true, true},
		{"{{ any() }}", nil, false, false},
		{"{{ absent() }}", nil, false, true},
		{"{{ absent() }}", "x", true, false},
		{"{{ uuid() }}", "123e4567-e89b-12d3-a456-426614174000", true, true},
		{"{{ uuid() }}", "nope", true, false},
		{"{{ regex('^ord-[0-9]+$') }}", "ord-12", true, true},
		{"{{ regex('^ord-') }}", "order", true, false},
		{"{{ gte(limit) }}", int64(10), true, true},
		{"{{ gt(limit) }}", 10.0, true, false},
		{"{{ lt(1.5) }}", int64(1), true, true},
		{"{{ len(2) }}", []any{1, 2}, true, true},
		{"{{ len(2) }}", "abc", true, false},
		{"{{ check(_ > limit && _ < 20) }}", int64(15), true, true},
		{"{{ check(_.startsWith('Gr')) }}", "Ada", true, false},
	}
	for _, c := range cases {
		m, ok := eval(t, c.expected, scope).(*match.Matcher)
		if !ok {
			t.Fatalf("%s did not give a matcher", c.expected)
		}
		if got, why := m.Fn(c.actual, c.present); got != c.ok {
			t.Errorf("%s on %v (present %v): got %v (%s), want %v", c.expected, c.actual, c.present, got, why, c.ok)
		}
	}
}

func TestMatchersInsideVariables(t *testing.T) {
	t.Parallel()
	// A doc string holding matchers is a variable expressions can pass along.
	doc := map[string]any{"id": &match.Matcher{Desc: "uuid()"}}
	got := eval(t, "{{ docstring }}", expr.Scope{"docstring": doc})
	if m, ok := got.(map[string]any)["id"].(*match.Matcher); !ok || m.Desc != "uuid()" {
		t.Fatalf("got %#v", got)
	}
}

func TestMatcherInTextIsAnError(t *testing.T) {
	t.Parallel()
	e, _ := expr.New()
	if _, err := e.Eval("id {{ uuid() }}", expr.Scope{}); err == nil {
		t.Fatal("want an error")
	}
}

func TestUUID4(t *testing.T) {
	t.Parallel()
	uuid4 := regexp.MustCompile(`^"[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}"$`)
	a := eval(t, "{{ uuid4() }}", expr.Scope{})
	b := eval(t, "{{ uuid4() }}", expr.Scope{})
	if !uuid4.MatchString(match.Format(a)) || a == b {
		t.Fatalf("got %v and %v", a, b)
	}
}

func TestUnsignedBeyondInt64IsAnError(t *testing.T) {
	t.Parallel()
	if got := eval(t, "{{ 9223372036854775807u }}", expr.Scope{}); got != int64(math.MaxInt64) {
		t.Errorf("largest whole number: got %v", got)
	}
	e, err := expr.New()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := e.Eval("{{ 9223372036854775808u }}", expr.Scope{}); err == nil {
		t.Errorf("want an error rather than a wrapped negative number, got %v", got)
	}
}
