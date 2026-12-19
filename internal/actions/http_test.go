package actions

import "testing"

func TestRedact(t *testing.T) {
	cases := map[string]string{
		"Bearer dev-desk":                     "Bearer dev-desk",
		"Bearer eyJhbGciOiJSUzI1NiJ9.payload": "Bearer eyJhbGci…(28 chars)",
		"session=abcdefghijklmnop":            "session=…(24 chars)",
	}
	for in, want := range cases {
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDecodeJSONKeepsIntegers(t *testing.T) {
	v, err := DecodeJSON([]byte(`{"n": 3, "f": 1.5, "l": [1]}`))
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]any)
	if m["n"] != int64(3) || m["f"] != 1.5 || m["l"].([]any)[0] != int64(1) {
		t.Fatalf("got %#v", m)
	}
}
