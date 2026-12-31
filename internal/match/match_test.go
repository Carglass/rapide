package match_test

import (
	"testing"

	"github.com/Carglass/rapide/internal/match"
)

func TestSubsetAndLists(t *testing.T) {
	t.Parallel()
	actual := map[string]any{
		"id":    "ord-1",
		"total": int64(3600),
		"items": []any{map[string]any{"sku": "book", "qty": 3.0}},
		"extra": true,
	}
	if ms := match.Match("$", map[string]any{"total": 3600.0, "items": []any{map[string]any{"qty": int64(3)}}}, actual); len(ms) != 0 {
		t.Fatalf("want a match, got %v", ms)
	}
	ms := match.Match("$", map[string]any{"id": "ord-2", "missing": "x", "items": []any{}}, actual)
	want := []string{
		`$.id: expected "ord-2", got "ord-1"`,
		`$.items: expected 0 items, got 1 items: [{"qty":3,"sku":"book"}]`,
		`$.missing: expected "x", got nothing (key is missing)`,
	}
	if len(ms) != len(want) {
		t.Fatalf("got %v", ms)
	}
	for i := range want {
		if ms[i].String() != want[i] {
			t.Errorf("mismatch %d:\n got %s\nwant %s", i, ms[i], want[i])
		}
	}
}

func TestMatcher(t *testing.T) {
	t.Parallel()
	even := &match.Matcher{Desc: "even()", Fn: func(a any, present bool) (bool, string) {
		n, ok := match.Number(a)
		return present && ok && int(n)%2 == 0, "odd"
	}}
	if ms := match.Match("$", map[string]any{"n": even}, map[string]any{"n": 4}); len(ms) != 0 {
		t.Fatalf("got %v", ms)
	}
	ms := match.Match("$", map[string]any{"n": even}, map[string]any{"n": 3})
	if len(ms) != 1 || ms[0].String() != "$.n: expected even(), got 3 (odd)" {
		t.Fatalf("got %v", ms)
	}
}

func TestTruncateKeepsRunes(t *testing.T) {
	t.Parallel()
	if got := match.Truncate("héllo", 2); got != "h…(5 more bytes)" {
		t.Fatalf("got %q", got)
	}
}
