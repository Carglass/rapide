package runner

import (
	"testing"

	"github.com/Carglass/rapide/internal/actions"
	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/feature"
)

func TestCheckAssertionSensitivityWithRealCELMatchers(t *testing.T) {
	t.Parallel()
	eng, err := expr.New()
	if err != nil {
		t.Fatal(err)
	}

	eval := func(raw any, obs any) any {
		t.Helper()
		v, err := eng.Eval(raw, expr.Scope{"observation": obs})
		if err != nil {
			t.Fatalf("eval %v: %v", raw, err)
		}
		return v
	}

	// Real checks are sensitive.
	if reason := checkAssertionSensitivity(int64(201), int64(201), nil, nil, nil); reason != "" {
		t.Errorf("literal int should be sensitive: %s", reason)
	}
	obs := map[string]any{"status": int64(200), "body": map[string]any{"id": "ord-1", "total": int64(300)}}
	strictExp := eval(map[string]any{
		"status": int64(200),
		"body": map[string]any{
			"id":         "{{ regex('^ord-[0-9]+$') }}",
			"total":      "{{ gte(300) }}",
			"deleted_at": "{{ absent() }}",
		},
	}, obs)
	if reason := checkAssertionSensitivity(strictExp, obs, nil, nil, nil); reason != "" {
		t.Errorf("real nested HTTP check should be sensitive: %s", reason)
	}

	// Empty map (top-level and nested) must escape.
	if reason := checkAssertionSensitivity(map[string]any{}, obs, nil, nil, nil); reason == "" {
		t.Errorf("empty expected map should escape")
	}
	if reason := checkAssertionSensitivity(map[string]any{"status": int64(200), "body": map[string]any{}}, obs, nil, nil, nil); reason == "" {
		t.Errorf("nested empty body map should escape")
	}

	// Root any() must escape.
	rootAny := eval("{{ any() }}", "hello")
	if reason := checkAssertionSensitivity(rootAny, "hello", nil, nil, nil); reason == "" {
		t.Errorf("root any() should escape")
	}

	// Real CEL check(true) nested inside body alongside strict sibling keys must escape.
	nestedTaut := eval(map[string]any{
		"status": int64(200),
		"body": map[string]any{
			"id":    "ord-1",
			"total": "{{ check(true) }}",
		},
	}, obs)
	if reason := checkAssertionSensitivity(nestedTaut, obs, nil, nil, nil); reason == "" {
		t.Errorf("nested real check(true) should escape even with strict sibling keys")
	}

	// [any(), any()] asserts list length 2 and must be considered sensitive.
	anyList := eval([]any{"{{ any() }}", "{{ any() }}"}, []any{"a", "b"})
	if reason := checkAssertionSensitivity(anyList, []any{"a", "b"}, nil, nil, nil); reason != "" {
		t.Errorf("[any(), any()] should be sensitive via list length: %s", reason)
	}
}

func TestProveSelfReferentialCaptureAcrossAliasesAndExpectValue(t *testing.T) {
	t.Parallel()
	eng, err := expr.New()
	if err != nil {
		t.Fatal(err)
	}
	httpObs := map[string]any{
		"status":  int64(200),
		"headers": map[string]any{"x-request-id": "req-2"},
		"body": map[string]any{
			"n":     int64(42),
			"price": int64(100),
			"state": "confirmed",
			"items": []any{
				map[string]any{"id": "a", "status": "x"},
				map[string]any{"id": "b", "status": "y"},
				map[string]any{"id": "c", "status": "z"},
			},
		},
	}

	captureAndCheck := func(t *testing.T, rec actions.AssertionRecord, extraVars map[string]any, docRaw any) (string, bool) {
		t.Helper()
		var got CapturedAssertion
		r := &run{
			engine:      eng,
			base:        expr.Scope{"vars": map[string]any{"old": "archived"}, "env": map[string]any{"OLD": "legacy"}},
			onAssertion: func(a CapturedAssertion) { got = a },
		}
		sc := &scenario{
			r:           r,
			sc:          &feature.Scenario{Name: "t", URI: "t.feature", Line: 1},
			uid:         "uid-123",
			currentStep: &feature.Step{Keyword: "Then ", Text: "check", Line: 2},
			vars:        extraVars,
			aliases:     map[string]any{},
			aliasEv:     map[string][]actions.EvidenceItem{},
			aliasObsID:  map[string]uint64{},
		}
		if sc.vars == nil {
			sc.vars = map[string]any{}
		}
		sc.SetLastObservation(httpObs, nil, "response", nil)
		if docRaw != nil {
			sc.stepDocRaw = docRaw
			sc.stepDocObsSeq = sc.obsSeq
			docVal, err := sc.Eval(docRaw)
			if err != nil {
				t.Fatalf("eval docstring: %v", err)
			}
			sc.step = expr.Scope{"docstring": docVal}
		}
		var err error
		if rec.Action == "expect.value" {
			rec.Actual, err = sc.Eval(rec.ValueRaw)
			if err != nil {
				t.Fatalf("eval value: %v", err)
			}
			rec.Expected, err = sc.Eval(rec.ExpectRaw)
			if err != nil {
				t.Fatalf("eval matches: %v", err)
			}
		} else {
			rec.Actual = httpObs
			rec.Expected, err = sc.Eval(rec.ExpectRaw)
			if err != nil {
				t.Fatalf("eval expect: %v", err)
			}
		}
		sc.RecordAssertion(rec)
		return evaluateCapturedAssertion(got)
	}

	// All self-referential tautologies must escape (including nested siblings,
	// structured value maps, boolean tautologies, and typed matchers).
	tautologies := []struct {
		name      string
		rec       actions.AssertionRecord
		extraVars map[string]any
		docRaw    any
	}{
		{
			name: "expect.response referencing observation",
			rec:  actions.AssertionRecord{Action: "expect.response", Alias: "response", RebindOnlyAlias: true, ExpectRaw: map[string]any{"status": "{{ observation.status }}"}},
		},
		{
			name: "expect.last referencing response",
			rec:  actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"status": "{{ response.status }}"}},
		},
		{
			name: "expect.last check(_ >= observation.body.n) integer tautology",
			rec:  actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"body": map[string]any{"n": "{{ check(_ >= observation.body.n) }}"}}},
		},
		{
			name: "expect.last check(_ >= _) self-reflexive tautology",
			rec:  actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"body": map[string]any{"n": "{{ check(_ >= _) }}"}}},
		},
		{
			name: "expect.value whitespace-variant identical templates",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ observation.status }}", ExpectRaw: "{{observation.status}}"},
		},
		{
			name: "expect.value observation vs observation.status subset",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ observation }}", ExpectRaw: map[string]any{"status": "{{ observation.status }}"}},
		},
		{
			name: "expect.value observation with strict sibling hiding self-ref leaf",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ observation }}", ExpectRaw: map[string]any{"status": int64(200), "body": map[string]any{"n": "{{ observation.body.n }}"}}},
		},
		{
			name: "expect.value structured map identical to matches",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: map[string]any{"n": "{{ observation.body.n }}"}, ExpectRaw: map[string]any{"n": "{{ observation.body.n }}"}},
		},
		{
			name: "expect.value invariant boolean tautology",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ observation.status == observation.status }}", ExpectRaw: true},
		},
		{
			name: "expect.value check(_ == observation.status)",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ observation.status }}", ExpectRaw: "{{ check(_ == observation.status) }}"},
		},
		{
			name: "expect.value typed gte(response.status) tautology",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ observation.status }}", ExpectRaw: "{{ gte(response.status) }}"},
		},
		{
			name: "expect.value parenthesized cross-alias self-equality",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ (response.status == observation.status) }}", ExpectRaw: true},
		},
		{
			name: "expect.value negated cross-alias self-inequality",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ response.status != observation.status }}", ExpectRaw: false},
		},
		{
			name: "expect.value structured map with strict sibling hiding cross-alias self-ref",
			rec: actions.AssertionRecord{
				Action:    "expect.value",
				ValueRaw:  map[string]any{"status": "{{ response.status }}", "price": "{{ response.body.price }}"},
				ExpectRaw: map[string]any{"status": int64(200), "price": "{{ observation.body.price }}"},
			},
		},
		{
			name: "expect.value structured list with strict sibling hiding gte self-ref",
			rec: actions.AssertionRecord{
				Action:    "expect.value",
				ValueRaw:  []any{"{{ response.status }}", "{{ response.body.price }}"},
				ExpectRaw: []any{int64(200), "{{ gte(observation.body.price) }}"},
			},
		},
		{
			name: "expect.value CEL-produced list with strict sibling hiding gte self-ref",
			rec: actions.AssertionRecord{
				Action:    "expect.value",
				ValueRaw:  "{{ [response.status, response.body.n] }}",
				ExpectRaw: []any{int64(200), "{{ gte(observation.body.n) }}"},
			},
		},
		{
			name: "expect.last sibling check(_ != null) must not hide check(_ >= _) tautology",
			rec:  actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"status": "{{ check(_ >= _) }}", "body": "{{ check(_ != null) }}"}},
		},
		{
			name:      "expect.value saved var vs gte(same var)",
			rec:       actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ first }}", ExpectRaw: "{{ gte(first) }}"},
			extraVars: map[string]any{"first": int64(42)},
		},
		{
			name:      "expect.value indexed saved var vs gte(same indexed var)",
			rec:       actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ first.items[0] }}", ExpectRaw: "{{ gte(first.items[0]) }}"},
			extraVars: map[string]any{"first": map[string]any{"items": []any{int64(42)}}},
		},
		{
			name:   "expect.response self-referential docstring plain template",
			rec:    actions.AssertionRecord{Action: "expect.response", Alias: "response", RebindOnlyAlias: true, ExpectRaw: map[string]any{"body": "{{ docstring }}"}},
			docRaw: map[string]any{"n": "{{ response.body.n }}"},
		},
		{
			name:   "expect.response self-referential docstring typed gte()",
			rec:    actions.AssertionRecord{Action: "expect.response", Alias: "response", RebindOnlyAlias: true, ExpectRaw: map[string]any{"body": "{{ docstring }}"}},
			docRaw: map[string]any{"n": "{{ gte(observation.body.n) }}"},
		},
		{
			name:   "expect.value self-referential docstring template",
			rec:    actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ response.body }}", ExpectRaw: "{{ docstring }}"},
			docRaw: map[string]any{"n": "{{ response.body.n }}"},
		},
		{
			name:   "expect.value compound size(items) vs self-referential docstring",
			rec:    actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ size(response.body.items) }}", ExpectRaw: "{{ docstring }}"},
			docRaw: "{{ size(response.body.items) }}",
		},
		{
			name: "unproven expression paired with vacuous any() must escape",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ size(response.body.items) >= 0 }}", ExpectRaw: "{{ any() }}"},
		},
	}
	for _, tc := range tautologies {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if reason, unproven := captureAndCheck(t, tc.rec, tc.extraVars, tc.docRaw); reason == "" || unproven {
				t.Errorf("tautology %q was not caught as escaped (reason=%q unproven=%v)", tc.name, reason, unproven)
			}
		})
	}

	// Valid assertions must all stay sensitive (no false escapes and not unproven).
	validChecks := []struct {
		name      string
		rec       actions.AssertionRecord
		extraVars map[string]any
		docRaw    any
	}{
		{
			name: "observation presence via any()",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ observation }}", ExpectRaw: map[string]any{"status": "{{ any() }}"}},
		},
		{
			name:      "independent variable vs observation",
			rec:       actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ first }}", ExpectRaw: "{{ observation }}"},
			extraVars: map[string]any{"first": httpObs},
		},
		{
			name:      "saved variable with .response field name",
			rec:       actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ order.response.code }}", ExpectRaw: "ok"},
			extraVars: map[string]any{"order": map[string]any{"response": map[string]any{"code": "ok"}}},
		},
		{
			name: "middle slice index items[1].id",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ observation.body.items[1].id }}", ExpectRaw: "b"},
		},
		{
			name: "slice exists predicate",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ observation.body.items.exists(i, i.id == 'b') }}", ExpectRaw: true},
		},
		{
			name: "slice filter expression",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ observation.body.items.filter(i, i.id == 'b')[0].status }}", ExpectRaw: "y"},
		},
		{
			name: "size(items) matches gte(1)",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ size(observation.body.items) }}", ExpectRaw: "{{ gte(1) }}"},
		},
		{
			name: "size(items) > 0",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ size(observation.body.items) > 0 }}", ExpectRaw: true},
		},
		{
			name: "status < 500 upper bound",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ response.status < 500 }}", ExpectRaw: true},
		},
		{
			name: "price < 5000000 large upper bound",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ response.body.price < 5000000 }}", ExpectRaw: true},
		},
		{
			name: "state != cancelled",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ observation.body.state != 'cancelled' }}", ExpectRaw: true},
		},
		{
			name: "expect.last check(_ != 'cancelled')",
			rec:  actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"body": map[string]any{"state": "{{ check(_ != 'cancelled') }}"}}},
		},
		{
			name: "expect.last check(_ != 500)",
			rec:  actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"status": "{{ check(_ != 500) }}"}},
		},
		{
			name: "expect.last check(_ != -1)",
			rec:  actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"status": "{{ check(_ != -1) }}"}},
		},
		{
			name: "expect.last check(!(_ in [500, 502]))",
			rec:  actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"status": "{{ check(!(_ in [500, 502])) }}"}},
		},
		{
			name: "expect.last check(_ != null) on int and map",
			rec:  actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"status": "{{ check(_ != null) }}", "body": "{{ check(_ != null) }}"}},
		},
		{
			name:      "expect.last check(_ != first)",
			rec:       actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"body": map[string]any{"state": "{{ check(_ != first) }}"}}},
			extraVars: map[string]any{"first": "draft"},
		},
		{
			name: "expect.last check(_ != vars.old)",
			rec:  actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"body": map[string]any{"state": "{{ check(_ != vars.old) }}"}}},
		},
		{
			name: "expect.last check(_ != uid)",
			rec:  actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"body": map[string]any{"state": "{{ check(_ != uid) }}"}}},
		},
		{
			name: "expect.last check(_ != env.OLD)",
			rec:  actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"body": map[string]any{"state": "{{ check(_ != env.OLD) }}"}}},
		},
		{
			name:      "expect.last check(!(_ in olds))",
			rec:       actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"body": map[string]any{"state": "{{ check(!(_ in olds)) }}"}}},
			extraVars: map[string]any{"olds": []any{"draft", "cancelled"}},
		},
		{
			name:      "expect.last check(!(_ in [first.n])) bracketed list literal",
			rec:       actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"status": "{{ check(!(_ in [first.n])) }}"}},
			extraVars: map[string]any{"first": map[string]any{"n": int64(500)}},
		},
		{
			name:      "expect.last check(_ != before.body) whole map",
			rec:       actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"body": "{{ check(_ != before.body) }}"}},
			extraVars: map[string]any{"before": map[string]any{"body": map[string]any{"n": int64(1)}}},
		},
		{
			name:      "expect.last check(_ != before.headers['x-request-id'])",
			rec:       actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"headers": map[string]any{"x-request-id": "{{ check(_ != before.headers['x-request-id']) }}"}}},
			extraVars: map[string]any{"before": map[string]any{"headers": map[string]any{"x-request-id": "req-1"}}},
		},
		{
			name:      "expect.last check(_ != size(first)) and computed string",
			rec:       actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"status": "{{ check(_ != size(first)) }}", "body": map[string]any{"state": "{{ check(_ != 'x-' + tag) }}"}}},
			extraVars: map[string]any{"first": []any{"a", "b", "c"}, "tag": "draft"},
		},
		{
			name: "size(items) <= 3 upper bound via list growth",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: "{{ size(response.body.items) }}", ExpectRaw: "{{ check(_ <= 3) }}"},
		},
		{
			name:      "expect.last negated group check(!(_ == size(a) || _ == size(b)))",
			rec:       actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"status": "{{ check(!(_ == size(a) || _ == size(b))) }}"}},
			extraVars: map[string]any{"a": []any{"x"}, "b": []any{"y", "z"}},
		},
		{
			name:      "expect.last map membership check(!(_ in forbidden))",
			rec:       actions.AssertionRecord{Action: "expect.last", ExpectRaw: map[string]any{"body": map[string]any{"state": "{{ check(!(_ in forbidden)) }}"}}},
			extraVars: map[string]any{"forbidden": map[string]any{"cancelled": true, "failed": true}},
		},
		{
			name:   "expect.response via docstring containing check(_ != null) and check(_ != 'cancelled')",
			rec:    actions.AssertionRecord{Action: "expect.response", Alias: "response", RebindOnlyAlias: true, ExpectRaw: map[string]any{"body": "{{ docstring }}"}},
			docRaw: map[string]any{"state": "{{ check(_ != 'cancelled') }}", "n": "{{ check(_ != null) }}"},
		},
		{
			name: "aligned structured list containing any() slot with compound expression",
			rec:  actions.AssertionRecord{Action: "expect.value", ValueRaw: []any{"{{ size(response.body.items) }}", "{{ response.status }}"}, ExpectRaw: []any{"{{ any() }}", int64(200)}},
		},
	}
	for _, tc := range validChecks {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			t.Parallel()
			if reason, unproven := captureAndCheck(t, tc.rec, tc.extraVars, tc.docRaw); reason != "" || unproven {
				t.Errorf("valid assertion %q was not proven sensitive (reason=%q unproven=%v)", tc.name, reason, unproven)
			}
		})
	}

	// Filter returning a subset object must NOT falsely report ESCAPED when ancestor container fails.
	if reason, unproven := captureAndCheck(t, actions.AssertionRecord{
		Action:    "expect.value",
		ValueRaw:  "{{ response.body.items.filter(i, i.id == 'b') }}",
		ExpectRaw: []any{map[string]any{"id": "b", "status": "y"}},
	}, nil, nil); reason != "" && !unproven {
		t.Errorf("valid filtered list check falsely escaped: %s", reason)
	}

	// Read-after-write step: docstring evaluated against observation #1, then
	// step makes a NEW request (observation #2) and asserts its body matches the
	// docstring. Must stay sensitive (not misclassified as self-referential).
	t.Run("valid/read-after-write docstring referencing previous response", func(t *testing.T) {
		t.Parallel()
		var got CapturedAssertion
		r := &run{
			engine:      eng,
			base:        expr.Scope{"vars": map[string]any{}},
			onAssertion: func(a CapturedAssertion) { got = a },
		}
		sc := &scenario{
			r:           r,
			sc:          &feature.Scenario{Name: "t", URI: "t.feature", Line: 1},
			currentStep: &feature.Step{Keyword: "Then ", Text: "reading back returns:", Line: 2},
			vars:        map[string]any{},
			aliases:     map[string]any{},
			aliasEv:     map[string][]actions.EvidenceItem{},
			aliasObsID:  map[string]uint64{},
		}
		// Observation #1 (prior POST response).
		sc.SetLastObservation(httpObs, nil, "response", nil)
		// Step start evaluates docstring referencing response from obs #1.
		sc.stepDocRaw = map[string]any{"n": "{{ response.body.n }}"}
		sc.stepDocObsSeq = sc.obsSeq
		docVal, err := sc.Eval(sc.stepDocRaw)
		if err != nil {
			t.Fatalf("eval docstring: %v", err)
		}
		sc.step = expr.Scope{"docstring": docVal}
		// Step performs a new GET request -> observation #2.
		getObs := map[string]any{"status": int64(200), "body": map[string]any{"n": int64(42)}}
		sc.SetLastObservation(getObs, nil, "response", nil)
		expRaw := map[string]any{"body": "{{ docstring }}"}
		expVal, err := sc.Eval(expRaw)
		if err != nil {
			t.Fatalf("eval expect: %v", err)
		}
		sc.RecordAssertion(actions.AssertionRecord{
			Action:    "http.request",
			Alias:     "response",
			Expected:  expVal,
			Actual:    getObs,
			ExpectRaw: expRaw,
		})
		if reason, unproven := evaluateCapturedAssertion(got); reason != "" || unproven {
			t.Errorf("valid read-after-write docstring falsely escaped/unproven: reason=%q unproven=%v", reason, unproven)
		}
	})

	// Unfalsifiable compound expression must be reported UNPROVEN, not claimed sensitive.
	if reason, unproven := captureAndCheck(t, actions.AssertionRecord{
		Action:    "expect.value",
		ValueRaw:  "{{ size(response.body.items) >= 0 }}",
		ExpectRaw: true,
	}, nil, nil); !unproven || reason == "" {
		t.Errorf("unfalsifiable size>=0 should be reported unproven, got reason=%q unproven=%v", reason, unproven)
	}
}
