package runner

import (
	"testing"

	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/match"
)

func newScenario(t *testing.T) *scenario {
	t.Helper()
	e, err := expr.New()
	if err != nil {
		t.Fatal(err)
	}
	return &scenario{
		r:    &run{engine: e, base: expr.Scope{"vars": map[string]any{}}},
		vars: map[string]any{},
		step: expr.Scope{"name": "Ada"},
	}
}

func TestSaveTargets(t *testing.T) {
	t.Parallel()
	s := newScenario(t)
	steps := []struct {
		target string
		value  any
	}{
		{"token", "t-1"},
		{"orders[name]", map[string]any{"id": "ord-1"}},
		{"orders[name].status", "pending"},
		{"orders['Grace'].id", "ord-2"},
		{"request_headers['X-Trace']", "abc"},
	}
	for _, st := range steps {
		if err := s.Save(st.target, st.value); err != nil {
			t.Fatalf("Save(%q): %v", st.target, err)
		}
	}
	want := `{"orders":{"Ada":{"id":"ord-1","status":"pending"},"Grace":{"id":"ord-2"}},"request_headers":{"X-Trace":"abc"},"token":"t-1"}`
	if got := match.Format(s.vars); got != want {
		t.Fatalf("vars\n got %s\nwant %s", got, want)
	}
}

func TestSaveRejects(t *testing.T) {
	t.Parallel()
	s := newScenario(t)
	for _, target := range []string{"response", "vars.x", "1abc", "orders[name", "token..x"} {
		if err := s.Save(target, 1); err == nil {
			t.Errorf("Save(%q): want an error", target)
		}
	}
	_ = s.Save("token", "t")
	if err := s.Save("token.x", 1); err == nil {
		t.Error("saving inside a string: want an error")
	}
}

func TestUIDIsStablePerScenario(t *testing.T) {
	t.Parallel()
	a, b := uid(1, "f.feature", 10), uid(1, "f.feature", 10)
	if a != b || len(a) != 8 || a == uid(2, "f.feature", 10) || a == uid(1, "f.feature", 11) {
		t.Fatalf("uids %s %s", a, b)
	}
}
