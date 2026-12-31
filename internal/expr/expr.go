// Package expr evaluates {{ }} templates whose expressions are written in CEL
// (https://cel.dev). It also provides the matcher functions used in
// expectations, such as uuid() and gte(3).
package expr

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
	"cel.dev/cel-go/ext"

	"github.com/Carglass/rapide/internal/match"
)

// Scope holds the variables an expression can read.
type Scope map[string]any

// Engine compiles and caches CEL programs.
type Engine struct {
	mu       sync.Mutex
	base     *cel.Env
	envs     map[string]*cel.Env
	programs map[string]cel.Program
}

// New returns an engine with rapide's functions registered.
func New() (*Engine, error) {
	opts := slices.Concat([]cel.EnvOption{
		cel.OptionalTypes(),
		cel.CrossTypeNumericComparisons(true),
		ext.Strings(),
		ext.Encoders(),
		ext.Math(),
		ext.Lists(),
	}, matcherFunctions())
	base, err := cel.NewEnv(opts...)
	if err != nil {
		return nil, err
	}
	// Values in scope may hold matchers, e.g. a doc string with {{ uuid() }}.
	base, err = base.Extend(cel.CustomTypeAdapter(&adapter{inner: base.CELTypeAdapter()}))
	if err != nil {
		return nil, err
	}
	return &Engine{base: base, envs: map[string]*cel.Env{}, programs: map[string]cel.Program{}}, nil
}

// Eval evaluates the templates in raw: every string containing {{ }}, inside
// maps and lists too. Map keys are left as written. A string that is exactly
// one {{ }} keeps the expression's type; any other string is interpolated.
func (e *Engine) Eval(raw any, scope Scope) (any, error) {
	switch v := raw.(type) {
	case string:
		return e.EvalString(v, scope)
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			r, err := e.Eval(item, scope)
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			r, err := e.Eval(item, scope)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	}
	return raw, nil
}

// EvalString evaluates one template string.
func (e *Engine) EvalString(s string, scope Scope) (any, error) {
	if !HasTemplate(s) {
		return s, nil
	}
	segs, err := parseTemplate(s)
	if err != nil {
		return nil, fmt.Errorf("template %q: %w", s, err)
	}
	if len(segs) == 1 && segs[0].isExpr {
		return e.evalExpr(segs[0].expr, scope)
	}
	var b strings.Builder
	for _, seg := range segs {
		if !seg.isExpr {
			b.WriteString(seg.text)
			continue
		}
		v, err := e.evalExpr(seg.expr, scope)
		if err != nil {
			return nil, err
		}
		text, err := Text(v)
		if err != nil {
			return nil, fmt.Errorf("{{ %s }}: %w", seg.expr, err)
		}
		b.WriteString(text)
	}
	return b.String(), nil
}

// Text renders a value inside interpolated text.
func Text(v any) (string, error) {
	switch x := v.(type) {
	case nil:
		return "null", nil
	case string:
		return x, nil
	case bool:
		return strconv.FormatBool(x), nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), nil
	case time.Time:
		return x.Format(time.RFC3339Nano), nil
	case *match.Matcher:
		return "", fmt.Errorf("matcher %s can only stand alone as an expected value, not inside text", x.Desc)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (e *Engine) evalExpr(src string, scope Scope) (any, error) {
	if pred, ok := checkCall(src); ok {
		return e.checkMatcher(pred, scope)
	}
	prg, err := e.program(src, scope)
	if err != nil {
		return nil, err
	}
	out, _, err := prg.Eval(map[string]any(scope))
	if err != nil {
		return nil, fmt.Errorf("{{ %s }}: %w", src, err)
	}
	v, err := native(out)
	if err != nil {
		return nil, fmt.Errorf("{{ %s }}: %w", src, err)
	}
	return v, nil
}

// checkMatcher builds the matcher for check(predicate): the predicate is
// evaluated against each actual value, bound to _.
func (e *Engine) checkMatcher(pred string, scope Scope) (*match.Matcher, error) {
	withActual := Scope{"_": nil}
	maps.Copy(withActual, scope)
	prg, err := e.program(pred, withActual)
	if err != nil {
		return nil, err
	}
	return &match.Matcher{
		Desc: "check(" + pred + ")",
		Fn: func(actual any, present bool) (bool, string) {
			if !present {
				return false, "key is missing"
			}
			vars := map[string]any{}
			maps.Copy(vars, withActual)
			vars["_"] = actual
			out, _, err := prg.Eval(vars)
			if err != nil {
				return false, err.Error()
			}
			b, ok := out.(types.Bool)
			if !ok {
				return false, fmt.Sprintf("predicate returned %s, not a bool", out.Type().TypeName())
			}
			return bool(b), ""
		},
	}, nil
}

func (e *Engine) program(src string, scope Scope) (cel.Program, error) {
	names := make([]string, 0, len(scope))
	for k := range scope {
		names = append(names, k)
	}
	sort.Strings(names)
	envKey := strings.Join(names, ",")

	e.mu.Lock()
	defer e.mu.Unlock()
	key := envKey + "\x00" + src
	if prg, ok := e.programs[key]; ok {
		return prg, nil
	}
	env, ok := e.envs[envKey]
	if !ok {
		vars := make([]cel.EnvOption, len(names))
		for i, n := range names {
			vars[i] = cel.Variable(n, cel.DynType)
		}
		var err error
		env, err = e.base.Extend(vars...)
		if err != nil {
			return nil, err
		}
		e.envs[envKey] = env
	}
	ast, iss := env.Compile(src)
	if iss.Err() != nil {
		msg := strings.TrimSpace(iss.Err().Error())
		if strings.Contains(msg, "undeclared reference") {
			msg += "\nvariables in scope: " + strings.Join(names, ", ")
		}
		return nil, fmt.Errorf("{{ %s }}: %s", src, msg)
	}
	prg, err := env.Program(ast)
	if err != nil {
		return nil, fmt.Errorf("{{ %s }}: %w", src, err)
	}
	e.programs[key] = prg
	return prg, nil
}

// native converts a CEL value to plain Go: nil, bool, int64, float64,
// string, time.Time, []any, map[string]any or *match.Matcher.
func native(v ref.Val) (any, error) {
	switch x := v.(type) {
	case *types.Err:
		return nil, x
	case types.Bool:
		return bool(x), nil
	case types.Int:
		return int64(x), nil
	case types.Uint:
		if x > math.MaxInt64 {
			return nil, fmt.Errorf("%d is too large: whole numbers go up to %d", uint64(x), int64(math.MaxInt64))
		}
		return int64(x), nil
	case types.Double:
		return float64(x), nil
	case types.String:
		return string(x), nil
	case types.Bytes:
		return string(x), nil
	case types.Timestamp:
		return x.Time, nil
	case types.Duration:
		return x.String(), nil
	case matcherVal:
		return x.m, nil
	}
	if v.Type() == types.NullType {
		return nil, nil
	}
	if opt, ok := v.(*types.Optional); ok {
		if !opt.HasValue() {
			return nil, nil
		}
		return native(opt.GetValue())
	}
	if m, ok := v.(traits.Mapper); ok {
		out := map[string]any{}
		it := m.Iterator()
		for it.HasNext() == types.True {
			k := it.Next()
			kv, err := native(k)
			if err != nil {
				return nil, err
			}
			val, err := native(m.Get(k))
			if err != nil {
				return nil, err
			}
			out[fmt.Sprint(kv)] = val
		}
		return out, nil
	}
	if l, ok := v.(traits.Lister); ok {
		var out []any
		it := l.Iterator()
		for it.HasNext() == types.True {
			item, err := native(it.Next())
			if err != nil {
				return nil, err
			}
			out = append(out, item)
		}
		if out == nil {
			out = []any{}
		}
		return out, nil
	}
	return v.Value(), nil
}

// adapter lets CEL read matchers held in variables.
type adapter struct{ inner types.Adapter }

func (a *adapter) NativeToValue(v any) ref.Val {
	switch x := v.(type) {
	case *match.Matcher:
		return matcherVal{x}
	case map[string]any:
		return types.NewStringInterfaceMap(a, x)
	case []any:
		return types.NewDynamicList(a, x)
	}
	return a.inner.NativeToValue(v)
}

// matcherType is the CEL type of the values matcher functions return.
var matcherType = types.NewOpaqueType("rapide.matcher") //nolint:gochecknoglobals // CEL compares types by identity, so there must be exactly one.

type matcherVal struct{ m *match.Matcher }

func (v matcherVal) ConvertToNative(reflect.Type) (any, error) { return v.m, nil }
func (v matcherVal) ConvertToType(ref.Type) ref.Val {
	return types.NewErr("a matcher cannot be converted")
}
func (v matcherVal) Equal(ref.Val) ref.Val { return types.False }
func (v matcherVal) Type() ref.Type        { return matcherType }
func (v matcherVal) Value() any            { return v.m }

func newUUID4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func matcherFunctions() []cel.EnvOption {
	zero := func(name string, m *match.Matcher) cel.EnvOption {
		return cel.Function(name, cel.Overload(name+"_matcher", []*cel.Type{}, matcherType,
			cel.FunctionBinding(func(...ref.Val) ref.Val { return matcherVal{m} })))
	}
	compare := func(name, op string, ok func(a, b float64) bool) cel.EnvOption {
		return cel.Function(name, cel.Overload(name+"_matcher", []*cel.Type{cel.DynType}, matcherType,
			cel.UnaryBinding(func(arg ref.Val) ref.Val {
				bound, err := native(arg)
				if err != nil {
					return types.NewErr("%s: %v", name, err)
				}
				limit, isNum := match.Number(bound)
				if !isNum {
					return types.NewErr("%s() needs a number, got %s", name, match.Format(bound))
				}
				desc := fmt.Sprintf("%s(%s)", name, match.Format(bound))
				return matcherVal{&match.Matcher{Desc: desc, Fn: func(actual any, present bool) (bool, string) {
					n, isNum := match.Number(actual)
					if !present || !isNum {
						return false, "not a number"
					}
					if ok(n, limit) {
						return true, ""
					}
					return false, fmt.Sprintf("not %s %s", op, match.Format(bound))
				}}}
			})))
	}
	return []cel.EnvOption{
		// uuid4() generates a random UUID, e.g. for idempotency keys.
		cel.Function("uuid4", cel.Overload("uuid4_generate", []*cel.Type{}, cel.StringType,
			cel.FunctionBinding(func(...ref.Val) ref.Val { return types.String(newUUID4()) }))),
		zero("any", &match.Matcher{Desc: "any()", Fn: func(_ any, present bool) (bool, string) {
			if present {
				return true, ""
			}
			return false, "key is missing"
		}}),
		zero("absent", &match.Matcher{Desc: "absent()", Fn: func(_ any, present bool) (bool, string) {
			if present {
				return false, "key should be missing"
			}
			return true, ""
		}}),
		zero("uuid", &match.Matcher{Desc: "uuid()", Fn: func(actual any, present bool) (bool, string) {
			s, ok := actual.(string)
			if present && ok && uuidPattern.MatchString(s) {
				return true, ""
			}
			return false, "not a UUID"
		}}),
		cel.Function("regex", cel.Overload("regex_matcher", []*cel.Type{cel.StringType}, matcherType,
			cel.UnaryBinding(func(arg ref.Val) ref.Val {
				s, ok := arg.(types.String)
				if !ok {
					return types.MaybeNoSuchOverloadErr(arg)
				}
				pattern := string(s)
				re, err := regexp.Compile(pattern)
				if err != nil {
					return types.NewErr("regex(%q): %v", pattern, err)
				}
				desc := fmt.Sprintf("regex(%s)", strconv.Quote(pattern))
				return matcherVal{&match.Matcher{Desc: desc, Fn: func(actual any, present bool) (bool, string) {
					s, ok := actual.(string)
					if !present || !ok {
						return false, "not a string"
					}
					if re.MatchString(s) {
						return true, ""
					}
					return false, "does not match"
				}}}
			}))),
		cel.Function("len", cel.Overload("len_matcher", []*cel.Type{cel.IntType}, matcherType,
			cel.UnaryBinding(func(arg ref.Val) ref.Val {
				n, ok := arg.(types.Int)
				if !ok {
					return types.MaybeNoSuchOverloadErr(arg)
				}
				want := int(n)
				desc := fmt.Sprintf("len(%d)", want)
				return matcherVal{&match.Matcher{Desc: desc, Fn: func(actual any, _ bool) (bool, string) {
					var n int
					switch a := actual.(type) {
					case []any:
						n = len(a)
					case map[string]any:
						n = len(a)
					case string:
						n = len([]rune(a))
					default:
						return false, "has no length"
					}
					if n == want {
						return true, ""
					}
					return false, fmt.Sprintf("length is %d", n)
				}}}
			}))),
		compare("gt", ">", func(a, b float64) bool { return a > b }),
		compare("gte", ">=", func(a, b float64) bool { return a >= b }),
		compare("lt", "<", func(a, b float64) bool { return a < b }),
		compare("lte", "<=", func(a, b float64) bool { return a <= b }),
	}
}
