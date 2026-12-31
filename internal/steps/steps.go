// Package steps matches Gherkin step text to step definitions written as
// Cucumber Expressions.
package steps

import (
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"

	ce "github.com/cucumber/cucumber-expressions/go/v20"

	"github.com/Carglass/rapide/internal/config"
)

// Registry holds compiled step definitions.
type Registry struct {
	types *ce.ParameterTypeRegistry
	defs  []*compiled
}

type compiled struct {
	def  *config.StepDef
	expr ce.Expression
}

// Match is a step definition that matched a step, with its arguments by name.
type Match struct {
	Def  *config.StepDef
	Args map[string]any
}

// UndefinedError means no definition matches a step.
type UndefinedError struct {
	Text    string
	Closest []*config.StepDef
	Snippet string
}

func (u *UndefinedError) Error() string { return "undefined step: " + u.Text }

// AmbiguousError means several of the project's definitions match a step.
type AmbiguousError struct {
	Text string
	Defs []*config.StepDef
}

func (a *AmbiguousError) Error() string { return "ambiguous step: " + a.Text }

// placeholders returns the {name} parameters of a Cucumber Expression, in
// order, skipping escaped braces.
func placeholders(pattern string) []string {
	var out []string
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			i++
		case '{':
			end := strings.IndexByte(pattern[i:], '}')
			if end < 0 {
				return out
			}
			out = append(out, pattern[i+1:i+end])
			i += end
		}
	}
	return out
}

// withoutPlaceholders removes the {name} parameters from a pattern.
func withoutPlaceholders(pattern string) string {
	for _, p := range placeholders(pattern) {
		pattern = strings.Replace(pattern, "{"+p+"}", " ", 1)
	}
	return pattern
}

// New compiles the custom parameter types and every step definition.
func New(cfg *config.Config) (*Registry, error) {
	r := &Registry{types: ce.NewParameterTypeRegistry()}
	var errs config.Errors
	for _, t := range cfg.Types {
		re, err := regexp.Compile(t.Regexp)
		if err != nil {
			errs = append(errs, &config.Error{Source: t.Source, Msg: fmt.Sprintf("type %q: %v", t.Name, err)})
			continue
		}
		pt, err := ce.NewParameterType(t.Name, []*regexp.Regexp{re}, "string",
			func(args ...*string) any {
				if len(args) == 0 || args[0] == nil {
					return ""
				}
				return *args[0]
			}, false, false, false)
		if err == nil {
			err = r.types.DefineParameterType(pt)
		}
		if err != nil {
			errs = append(errs, &config.Error{Source: t.Source, Msg: fmt.Sprintf("type %q: %v", t.Name, err)})
		}
	}
	for _, def := range cfg.Steps {
		expr, err := ce.NewCucumberExpression(def.Pattern, r.types)
		if err != nil {
			errs = append(errs, &config.Error{Source: def.Source, Msg: fmt.Sprintf("pattern %q: %v", def.Pattern, firstLine(err.Error()))})
			continue
		}
		n := len(placeholders(def.Pattern))
		if n != len(def.Params) {
			msg := fmt.Sprintf("pattern %q has %d placeholder(s) but params names %d", def.Pattern, n, len(def.Params))
			if len(def.Params) == 0 {
				msg += "; name them in order, e.g. params: [" + strings.Join(exampleNames(n), ", ") + "]"
			}
			errs = append(errs, &config.Error{Source: def.Source, Msg: msg})
			continue
		}
		r.defs = append(r.defs, &compiled{def: def, expr: expr})
	}
	if len(errs) > 0 {
		return nil, errs
	}
	return r, nil
}

// Defs returns every definition, the project's first.
func (r *Registry) Defs() []*config.StepDef {
	out := make([]*config.StepDef, len(r.defs))
	for i, c := range r.defs {
		out[i] = c.def
	}
	return out
}

// Find returns the definition matching text. The project's definitions take
// precedence over built-in ones; two matching project definitions are ambiguous.
func (r *Registry) Find(text string) (*Match, error) {
	var project, builtin []*Match
	for _, c := range r.defs {
		args, err := c.expr.Match(text)
		if err != nil || args == nil {
			continue
		}
		m := &Match{Def: c.def, Args: map[string]any{}}
		for i, a := range args {
			if i < len(c.def.Params) {
				m.Args[c.def.Params[i]] = normalize(a.GetValue())
			}
		}
		if c.def.Builtin {
			builtin = append(builtin, m)
		} else {
			project = append(project, m)
		}
	}
	candidates := project
	if len(candidates) == 0 {
		candidates = builtin
	}
	switch len(candidates) {
	case 1:
		return candidates[0], nil
	case 0:
		return nil, &UndefinedError{Text: text, Closest: r.closest(text, 3), Snippet: r.Snippet(text)}
	}
	amb := &AmbiguousError{Text: text}
	for _, m := range candidates {
		amb.Defs = append(amb.Defs, m.Def)
	}
	return nil, amb
}

func normalize(v any) any {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case float32:
		return float64(x)
	case *string:
		if x == nil {
			return ""
		}
		return *x
	}
	if v != nil && reflect.TypeOf(v).Kind() == reflect.Pointer {
		return fmt.Sprint(reflect.ValueOf(v).Elem().Interface())
	}
	return v
}

// Snippet proposes a definition for an undefined step.
func (r *Registry) Snippet(text string) string {
	gen := ce.NewCucumberExpressionGenerator(r.types).GenerateExpressions(text)
	if len(gen) == 0 {
		return ""
	}
	g := gen[0]
	var b strings.Builder
	fmt.Fprintf(&b, "- step: %s\n", quoteYAML(g.Source()))
	if names := g.ParameterNames(); len(names) > 0 {
		fmt.Fprintf(&b, "  params: [%s]\n", strings.Join(names, ", "))
	}
	b.WriteString("  do: []")
	return b.String()
}

func quoteYAML(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// closest returns up to n definitions whose wording is nearest to text.
func (r *Registry) closest(text string, n int) []*config.StepDef {
	type scored struct {
		def   *config.StepDef
		score float64
	}
	words := wordSet(text)
	var all []scored
	for _, c := range r.defs {
		s := similarity(words, wordSet(withoutPlaceholders(c.def.Pattern)))
		if s >= 0.3 {
			all = append(all, scored{c.def, s})
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].score > all[j].score })
	var out []*config.StepDef
	for i := 0; i < len(all) && i < n; i++ {
		out = append(out, all[i].def)
	}
	return out
}

var nonWord = regexp.MustCompile(`[^\p{L}\p{N}]+`)

func wordSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range nonWord.Split(strings.ToLower(s), -1) {
		if w != "" {
			out[w] = true
		}
	}
	return out
}

// similarity is the Jaccard index of two word sets.
func similarity(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for w := range a {
		if b[w] {
			inter++
		}
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}

func exampleNames(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("arg%d", i+1)
	}
	return out
}

func firstLine(s string) string {
	if before, _, ok := strings.Cut(s, "\n"); ok {
		return before
	}
	return s
}
