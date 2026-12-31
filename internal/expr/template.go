package expr

import (
	"errors"
	"strings"
)

// segment is a piece of a template: literal text, or a CEL expression.
type segment struct {
	text   string
	expr   string
	isExpr bool
}

// HasTemplate reports whether s contains a {{ }} expression.
func HasTemplate(s string) bool { return strings.Contains(s, "{{") }

// parseTemplate splits s into text and {{ expression }} segments. The closing
// braces are found outside CEL string literals and nested braces, so map
// literals such as {{ {'a': {'b': 1}} }} work.
func parseTemplate(s string) ([]segment, error) {
	var segs []segment
	for {
		start := strings.Index(s, "{{")
		if start < 0 {
			if s != "" {
				segs = append(segs, segment{text: s})
			}
			return segs, nil
		}
		if start > 0 {
			segs = append(segs, segment{text: s[:start]})
		}
		end, err := closing(s, start+2)
		if err != nil {
			return nil, err
		}
		inner := strings.TrimSpace(s[start+2 : end])
		if inner == "" {
			return nil, errors.New("empty expression {{ }}")
		}
		segs = append(segs, segment{expr: inner, isExpr: true})
		s = s[end+2:]
	}
}

// closing returns the index of the "}}" that closes an expression starting at i.
func closing(s string, i int) (int, error) {
	depth := 0
	var quote byte
	for ; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			switch c {
			case '\\':
				i++
			case quote:
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '{':
			depth++
		case '}':
			if depth == 0 {
				if i+1 < len(s) && s[i+1] == '}' {
					return i, nil
				}
				return 0, errors.New("unbalanced '}' in expression")
			}
			depth--
		}
	}
	return 0, errors.New("missing closing }}")
}

// checkCall returns the predicate inside check(...) when expr is exactly a
// call to check, so the predicate can be evaluated later against each actual value.
func checkCall(expr string) (string, bool) {
	const prefix = "check("
	if !strings.HasPrefix(expr, prefix) || !strings.HasSuffix(expr, ")") {
		return "", false
	}
	// The parenthesis opened by check( must close at the very end.
	depth := 0
	var quote byte
	for i := len(prefix) - 1; i < len(expr); i++ {
		c := expr[i]
		if quote != 0 {
			switch c {
			case '\\':
				i++
			case quote:
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 && i != len(expr)-1 {
				return "", false
			}
		}
	}
	return strings.TrimSpace(expr[len(prefix) : len(expr)-1]), depth == 0
}
