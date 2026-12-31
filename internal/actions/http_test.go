package actions_test

import (
	"reflect"
	"testing"

	"github.com/Carglass/rapide/internal/actions"
)

func TestRedact(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"Bearer dev-desk":                     "Bearer dev-desk",
		"Bearer eyJhbGciOiJSUzI1NiJ9.payload": "Bearer eyJhbGci…(28 chars)",
		"session=abcdefghijklmnop":            "session=…(24 chars)",
	}
	for in, want := range cases {
		if got := actions.Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDecodeJSONKeepsIntegers(t *testing.T) {
	t.Parallel()
	v, err := actions.DecodeJSON([]byte(`{"n": 3, "f": 1.5, "l": [1]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"n": int64(3), "f": 1.5, "l": []any{int64(1)}}
	if !reflect.DeepEqual(v, want) {
		t.Fatalf("got %#v", v)
	}
}
