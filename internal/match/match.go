// Package match compares an expected value against an actual one.
//
// Maps are compared as subsets: every key listed in the expected map must
// match, and keys it does not list are ignored. Lists are compared element by
// element and must have the same length. Numbers compare by value whatever
// their Go type. A *Matcher in the expected value decides for itself.
package match

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Matcher is an expectation that is not a literal value, such as uuid() or gte(3).
type Matcher struct {
	// Desc is how the matcher is shown in failures, e.g. "gte(3)".
	Desc string
	// Fn reports whether actual satisfies the matcher. present is false when
	// the key is missing from its map. The string explains a mismatch.
	Fn func(actual any, present bool) (bool, string)
}

func (m *Matcher) String() string { return m.Desc }

// Mismatch is one difference between the expected and actual values.
type Mismatch struct {
	Path     string `json:"path"`
	Expected string `json:"expected"`
	Actual   string `json:"actual"`
	Reason   string `json:"reason,omitempty"`
}

func (m Mismatch) String() string {
	s := fmt.Sprintf("%s: expected %s, got %s", m.Path, m.Expected, m.Actual)
	if m.Reason != "" {
		s += " (" + m.Reason + ")"
	}
	return s
}

// Match returns the differences between expected and actual, rooted at path.
func Match(path string, expected, actual any) []Mismatch {
	return match(path, expected, actual, true)
}

func match(path string, expected, actual any, present bool) []Mismatch {
	if m, ok := expected.(*Matcher); ok {
		ok, why := m.Fn(actual, present)
		if ok {
			return nil
		}
		return []Mismatch{{Path: path, Expected: m.Desc, Actual: describe(actual, present), Reason: why}}
	}
	if !present {
		return []Mismatch{{Path: path, Expected: Format(expected), Actual: "nothing (key is missing)"}}
	}
	switch exp := expected.(type) {
	case map[string]any:
		act, ok := actual.(map[string]any)
		if !ok {
			return []Mismatch{{Path: path, Expected: "an object", Actual: Format(actual)}}
		}
		var out []Mismatch
		for _, k := range sortedKeys(exp) {
			v, has := act[k]
			out = append(out, match(path+"."+k, exp[k], v, has)...)
		}
		return out
	case []any:
		act, ok := actual.([]any)
		if !ok {
			return []Mismatch{{Path: path, Expected: "a list", Actual: Format(actual)}}
		}
		if len(act) != len(exp) {
			return []Mismatch{{
				Path:     path,
				Expected: fmt.Sprintf("%d items", len(exp)),
				Actual:   fmt.Sprintf("%d items: %s", len(act), Format(actual)),
			}}
		}
		var out []Mismatch
		for i := range exp {
			out = append(out, match(fmt.Sprintf("%s[%d]", path, i), exp[i], act[i], true)...)
		}
		return out
	}
	if Equal(expected, actual) {
		return nil
	}
	return []Mismatch{{Path: path, Expected: Format(expected), Actual: Format(actual)}}
}

// Equal reports whether two scalar values are equal. Numbers compare by
// value, so int64(3) equals float64(3).
func Equal(a, b any) bool {
	if fa, ok := Number(a); ok {
		fb, ok := Number(b)
		return ok && fa == fb
	}
	switch av := a.(type) {
	case nil:
		return b == nil
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	}
	return Format(a) == Format(b)
}

// Number converts any Go number to a float64.
func Number(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case float32:
		return float64(n), true
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func describe(actual any, present bool) string {
	if !present {
		return "nothing (key is missing)"
	}
	return Format(actual)
}

// Format renders a value compactly for failure messages.
func Format(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case *Matcher:
		return x.Desc
	case string:
		return strconv.Quote(Truncate(x, 300))
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1e15 {
			return strconv.FormatInt(int64(x), 10)
		}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return Truncate(string(b), 300)
}

// Truncate shortens s to at most n bytes, marking the cut.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !isRuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("…(%d more bytes)", len(s)-cut)
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Summary joins mismatches, one per line.
func Summary(ms []Mismatch) string {
	lines := make([]string, len(ms))
	for i, m := range ms {
		lines[i] = m.String()
	}
	return strings.Join(lines, "\n")
}
