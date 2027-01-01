package runner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Carglass/rapide/internal/config"
	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/match"
	"github.com/Carglass/rapide/internal/report"
)

// ProveOptions configures `rapide prove`.
type ProveOptions struct {
	ConfigPath string
	Paths      []string
	Tags       string
	OutDir     string
	Seed       int64
	Fault      string // optional: run only this declared fault
	NoFaults   bool   // skip declared faults; only run observation perturbation
	Version    string
	Stdout     io.Writer
}

// Prove proves that passing scenarios are actually sensitive to failures:
//  1. Runs the baseline suite and confirms every evaluated expectation (down to
//     every nested leaf and under re-evaluation for self-references) fails when
//     its observed value is perturbed.
//  2. Runs any declared faults: in rapide.yaml and confirms each injected
//     defect is caught by a real assertion failure rather than escaping green.
func Prove(ctx context.Context, o ProveOptions) int {
	// Validate --fault upfront before paying for a baseline run.
	if !o.NoFaults && o.Fault != "" {
		cfgPath := o.ConfigPath
		if cfgPath == "" {
			cwd, _ := os.Getwd()
			if found, err := config.Find(cwd); err == nil {
				cfgPath = found
			}
		}
		if cfgPath != "" {
			if cfg, _ := config.Load(cfgPath); cfg != nil {
				found := false
				for _, f := range cfg.Faults {
					if f.Name == o.Fault {
						found = true
						break
					}
				}
				if !found {
					fmt.Fprintf(o.Stdout, "CONFIG ERROR\n  unknown fault %q\n", o.Fault)
					return ExitConfig
				}
			}
		}
	}

	var captured []CapturedAssertion
	var baseBuf bytes.Buffer
	code, rep := runWithReport(ctx, Options{
		ConfigPath: o.ConfigPath,
		Paths:      o.Paths,
		Tags:       o.Tags,
		OutDir:     o.OutDir,
		Seed:       o.Seed,
		Version:    o.Version,
		Stdout:     &baseBuf,
		OnAssertion: func(a CapturedAssertion) {
			captured = append(captured, a)
		},
	})
	if code != ExitPassed {
		fmt.Fprintf(o.Stdout, "PROVE  baseline failed (exit %d); fix baseline before proving sensitivity:\n\n%s", code, baseBuf.String())
		return code
	}

	// 1. Observation perturbation sensitivity proof.
	escapedAssertions := 0
	unprovenAssertions := 0
	for _, a := range captured {
		reason, unproven := evaluateCapturedAssertion(a)
		if unproven {
			unprovenAssertions++
			fmt.Fprintf(o.Stdout, "UNPROVEN %s:%d  %s\n", a.ScenarioURI, a.StepLine, a.StepText)
			fmt.Fprintf(o.Stdout, "         action %s (%s): %s\n", a.Action, a.ActionSource, reason)
		} else if reason != "" {
			escapedAssertions++
			fmt.Fprintf(o.Stdout, "ESCAPED  %s:%d  %s\n", a.ScenarioURI, a.StepLine, a.StepText)
			fmt.Fprintf(o.Stdout, "         action %s (%s): %s\n", a.Action, a.ActionSource, reason)
		}
	}
	sensitive := len(captured) - escapedAssertions - unprovenAssertions
	scCount := 0
	selectedScenarios := map[string]bool{}
	if rep != nil {
		scCount = len(rep.Scenarios)
		for _, s := range rep.Scenarios {
			selectedScenarios[s.Name] = true
		}
	}
	var notes []string
	if escapedAssertions > 0 {
		notes = append(notes, fmt.Sprintf("%d escaped", escapedAssertions))
	}
	if unprovenAssertions > 0 {
		notes = append(notes, fmt.Sprintf("%d unproven", unprovenAssertions))
	}
	if len(notes) == 0 {
		fmt.Fprintf(o.Stdout, "PROVE  assertions: %d/%d sensitive across %d scenario%s\n", sensitive, len(captured), scCount, plural(scCount))
	} else {
		fmt.Fprintf(o.Stdout, "PROVE  assertions: %d/%d sensitive across %d scenario%s (%s)\n", sensitive, len(captured), scCount, plural(scCount), strings.Join(notes, ", "))
	}

	// 2. Declared fault sensitivity proof.
	unprovenFaults := 0
	if !o.NoFaults && rep != nil && rep.Config != "" {
		cfg, err := config.Load(rep.Config)
		if err == nil && cfg != nil && len(cfg.Faults) > 0 {
			faults := cfg.Faults
			if o.Fault != "" {
				var filtered []*config.Fault
				for _, f := range faults {
					if f.Name == o.Fault {
						filtered = append(filtered, f)
					}
				}
				if len(filtered) == 0 {
					fmt.Fprintf(o.Stdout, "CONFIG ERROR\n  unknown fault %q\n", o.Fault)
					return ExitConfig
				}
				faults = filtered
			}

			seed := o.Seed
			if seed == 0 && rep.Seed != 0 {
				seed = rep.Seed
			}
			filtered := len(o.Paths) > 0 || o.Tags != ""
			for _, f := range faults {
				expectedInSelection := intersectSelected(f.ExpectFail, selectedScenarios)
				if len(f.ExpectFail) > 0 && filtered && len(expectedInSelection) == 0 {
					if o.Fault != "" {
						fmt.Fprintf(o.Stdout, "CONFIG ERROR\n  fault %q targets scenarios not in the current path/--tags selection\n", f.Name)
						return ExitConfig
					}
					fmt.Fprintf(o.Stdout, "SKIP   fault %s (expect_fail scenarios not in selection)\n", f.Name)
					continue
				}
				wantFail := f.ExpectFail
				if filtered && len(expectedInSelection) > 0 {
					wantFail = expectedInSelection
				}
				switch proveFault(ctx, o, rep.Config, seed, f, wantFail) {
				case ExitPassed:
				case ExitInterrupted:
					return ExitInterrupted
				default:
					unprovenFaults++
				}
			}
		} else if o.Fault != "" {
			fmt.Fprintf(o.Stdout, "CONFIG ERROR\n  unknown fault %q (no faults declared in %s)\n", o.Fault, filepath.Base(rep.Config))
			return ExitConfig
		}
	}

	if escapedAssertions > 0 || unprovenFaults > 0 {
		return ExitFailed
	}
	return ExitPassed
}

// proveFault runs the suite with one fault injected and prints the outcome. It
// returns ExitPassed only when the scenarios in wantFail caught the fault.
func proveFault(ctx context.Context, o ProveOptions, cfgPath string, seed int64, f *config.Fault, wantFail []string) int {
	tmpOut, err := os.MkdirTemp("", "rapide-prove-*")
	if err != nil {
		fmt.Fprintf(o.Stdout, "PROVE  fault %s: could not create temp dir: %v\n", f.Name, err)
		return ExitFailed
	}
	defer func() { _ = os.RemoveAll(tmpOut) }()
	code, rep := runWithReport(ctx, Options{
		ConfigPath: cfgPath,
		Paths:      o.Paths,
		Tags:       o.Tags,
		OutDir:     tmpOut,
		Seed:       seed,
		Version:    o.Version,
		Stdout:     io.Discard,
		FaultEnv:   f.Env,
	})
	switch code {
	case ExitInterrupted:
		return ExitInterrupted
	case ExitConfig, ExitSUT:
		// Nothing escaped: the run broke before the checks could judge the fault.
		fmt.Fprintf(o.Stdout, "INVALID  fault %s (%s): the run broke with this fault injected, so it does not show whether the checks catch it\n", f.Name, f.Source)
		printRunError(o.Stdout, rep.Error)
		return ExitFailed
	}
	if reason := checkFaultCaught(wantFail, code, rep); reason != "" {
		fmt.Fprintf(o.Stdout, "ESCAPED  fault %s (%s): %s\n", f.Name, f.Source, reason)
		return ExitFailed
	}
	fmt.Fprintf(o.Stdout, "PROVE  fault %s: CAUGHT (%d scenario%s failed)\n", f.Name, rep.Summary.Failed, plural(rep.Summary.Failed))
	return ExitPassed
}

// printRunError prints what broke a run, indented under the line above it. It
// names no run folder because fault runs do not keep theirs.
func printRunError(w io.Writer, e *report.RunError) {
	if e == nil {
		return
	}
	cwd, _ := os.Getwd()
	var buf bytes.Buffer
	(&report.Printer{W: &buf, Cwd: cwd, ProjectRoot: cwd}).RunError(e, "")
	for line := range strings.Lines(buf.String()) {
		fmt.Fprintf(w, "         %s", line)
	}
}

func intersectSelected(names []string, selected map[string]bool) []string {
	var out []string
	for _, n := range names {
		if selected[n] {
			out = append(out, n)
		}
	}
	return out
}

func checkFaultCaught(wantFail []string, code int, rep *report.Report) string {
	if code == ExitPassed {
		return "all scenarios still passed with fault injected"
	}
	// Require actual assertion failures (not infrastructure/protocol errors).
	assertFailed := map[string]bool{}
	otherFailed := 0
	if rep != nil {
		for _, s := range rep.Scenarios {
			if s.Status != report.Failed {
				continue
			}
			st := s.FailedStep()
			if st != nil && st.Error != nil && st.Error.Kind == "assertion" {
				assertFailed[s.Name] = true
			} else {
				otherFailed++
			}
		}
	}
	if len(wantFail) == 0 {
		if len(assertFailed) == 0 {
			if otherFailed > 0 {
				return "scenarios failed with runtime/protocol errors rather than assertions"
			}
			return "no scenario failed an assertion"
		}
		return ""
	}
	var missed []string
	for _, want := range wantFail {
		if !assertFailed[want] {
			missed = append(missed, want)
		}
	}
	if len(missed) > 0 {
		return fmt.Sprintf("expected assertion failure in %s, but those scenarios did not fail an assertion", strings.Join(missed, ", "))
	}
	return ""
}

// evaluateCapturedAssertion runs tautology and perturbation sensitivity checks
// on a single captured assertion. ESCAPED always dominates UNPROVEN so an
// unproven value expression paired with a vacuous matcher (e.g. any()) still
// fails prove.
func evaluateCapturedAssertion(a CapturedAssertion) (reason string, unproven bool) {
	defer func() {
		if reason != "" && a.Sanitize != nil {
			if ms := a.Sanitize([]match.Mismatch{{Reason: reason}}, nil); len(ms) > 0 {
				reason = ms[0].Reason
			}
		}
	}()
	if a.SelfReferential {
		return "self-referential expectation compares a template to itself", false
	}
	if a.CheckValueTautology != nil {
		reason, unproven = a.CheckValueTautology()
		if reason != "" && !unproven {
			return reason, false
		}
	}
	if sensReason := checkAssertionSensitivity(a.Expected, a.Actual, a.Reeval, a.LeafCandidates, a.Sanitize); sensReason != "" {
		return sensReason, false
	}
	return reason, unproven
}

// checkAssertionSensitivity perturbs actual and verifies that EVERY leaf in
// expected (including nested maps/lists) rejects value perturbation, and that
// re-evaluating self-referential expectations (e.g. "{{ observation }}") still
// catches perturbations. Returns "" if sensitive, or an explanation.
func checkAssertionSensitivity(expected, actual any, reeval func(mutated any) (any, error), leafCands func(any) []any, sanitize func([]match.Mismatch, any) []match.Mismatch) string {
	if reeval != nil {
		if baseExp, err := reeval(actual); err == nil {
			if ms := match.Match("$", baseExp, actual); len(ms) > 0 {
				return "assertion could not be reproduced under its captured scope"
			}
		}
	}
	if reason := checkNodeSensitivity("$", expected, actual, func(mutated any) any { return mutated }, expected, reeval, leafCands, sanitize); reason != "" {
		return reason
	}
	return ""
}

func formatLeafExp(path string, leafExp any, sanitize func([]match.Mismatch, any) []match.Mismatch) string {
	formatted := match.Format(leafExp)
	if sanitize != nil {
		ms := sanitize([]match.Mismatch{{Path: path, Expected: formatted}}, nil)
		if len(ms) > 0 {
			formatted = ms[0].Expected
		}
	}
	return formatted
}

func evalForMatch(rootExpected any, mutatedRoot any, reeval func(any) (any, error)) (any, bool) {
	if reeval != nil {
		ev, err := reeval(mutatedRoot)
		if err != nil {
			return nil, false
		}
		return ev, true
	}
	return rootExpected, true
}

func checkNodeSensitivity(path string, exp, act any, rebuild func(any) any, rootExpected any, reeval func(any) (any, error), leafCands func(any) []any, sanitize func([]match.Mismatch, any) []match.Mismatch) string {
	switch e := exp.(type) {
	case map[string]any:
		if len(e) == 0 {
			return path + " is an empty map {}, which matches any object"
		}
		actMap, ok := act.(map[string]any)
		if !ok {
			return testCandidates(path, exp, []any{nil, "__rapide_mutated__", int64(999999)}, rebuild, rootExpected, reeval, sanitize)
		}
		keys := make([]string, 0, len(e))
		for k := range e {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			subExp := e[k]
			subAct, present := actMap[k]
			childPath := path + "." + k
			if !present {
				// Key is absent (e.g. expected absent()): inserting a value must fail.
				cp := cloneMap(actMap)
				cp[k] = "__rapide_mutated__"
				mutRoot := rebuild(cp)
				if effExp, ok := evalForMatch(rootExpected, mutRoot, reeval); ok {
					if ms := match.Match("$", effExp, mutRoot); len(ms) == 0 {
						return fmt.Sprintf("field %s (%s) stayed green when key was added", childPath, formatLeafExp(childPath, subExp, sanitize))
					}
				}
				continue
			}
			// If this leaf is explicitly any(), test presence via key deletion.
			if m, isMatcher := subExp.(*match.Matcher); isMatcher && m.Desc == "any()" {
				cp := cloneMap(actMap)
				delete(cp, k)
				mutRoot := rebuild(cp)
				if effExp, ok := evalForMatch(rootExpected, mutRoot, reeval); ok {
					if ms := match.Match("$", effExp, mutRoot); len(ms) == 0 {
						return fmt.Sprintf("field %s (%s) stayed green when key was deleted", childPath, m.Desc)
					}
				}
				continue
			}
			childRebuild := func(newVal any) any {
				cp := cloneMap(actMap)
				cp[k] = newVal
				return rebuild(cp)
			}
			if reason := checkNodeSensitivity(childPath, subExp, subAct, childRebuild, rootExpected, reeval, leafCands, sanitize); reason != "" {
				return reason
			}
		}
		return ""

	case []any:
		actList, ok := act.([]any)
		if !ok {
			return testCandidates(path, exp, []any{nil, "__rapide_mutated__"}, rebuild, rootExpected, reeval, sanitize)
		}
		if len(e) == 0 {
			// Empty list expectation: adding an element must fail.
			mutRoot := rebuild([]any{"__rapide_mutated__"})
			if effExp, ok := evalForMatch(rootExpected, mutRoot, reeval); ok {
				if ms := match.Match("$", effExp, mutRoot); len(ms) == 0 {
					return path + " ([]) stayed green when an element was added"
				}
			}
			return ""
		}
		for i := 0; i < len(e) && i < len(actList); i++ {
			idx := i
			// An any() list slot asserts list length / slot presence.
			if m, isMatcher := e[idx].(*match.Matcher); isMatcher && m.Desc == "any()" {
				shortened := append(append([]any(nil), actList[:idx]...), actList[idx+1:]...)
				mutRoot := rebuild(shortened)
				if effExp, ok := evalForMatch(rootExpected, mutRoot, reeval); ok {
					if ms := match.Match("$", effExp, mutRoot); len(ms) == 0 {
						return fmt.Sprintf("%s[%d] (%s) stayed green when list length changed", path, idx, m.Desc)
					}
				}
				continue
			}
			elemRebuild := func(newVal any) any {
				cp := append([]any(nil), actList...)
				cp[idx] = newVal
				return rebuild(cp)
			}
			if reason := checkNodeSensitivity(fmt.Sprintf("%s[%d]", path, idx), e[idx], actList[idx], elemRebuild, rootExpected, reeval, leafCands, sanitize); reason != "" {
				return reason
			}
		}
		return ""

	default:
		// Extract extra perturbation candidates directly from the evaluated
		// check(...) matcher's predicate source so candidates stay strictly
		// leaf-scoped and also work when matchers arrive via doc strings or vars.
		var extra []any
		if m, ok := exp.(*match.Matcher); ok && leafCands != nil && strings.HasPrefix(m.Desc, "check(") {
			extra = leafCands("{{ " + m.Desc + " }}")
		}
		return testCandidates(path, exp, perturbScalar(act, extra), rebuild, rootExpected, reeval, sanitize)
	}
}

func testCandidates(path string, leafExp any, candidates []any, rebuild func(any) any, rootExpected any, reeval func(any) (any, error), sanitize func([]match.Mismatch, any) []match.Mismatch) string {
	tested := 0
	for _, c := range candidates {
		mutRoot := rebuild(c)
		effExp, ok := evalForMatch(rootExpected, mutRoot, reeval)
		if !ok {
			continue
		}
		tested++
		if ms := match.Match("$", effExp, mutRoot); len(ms) > 0 {
			return ""
		}
	}
	if tested == 0 {
		// Every re-evaluation failed with a CEL runtime error, which would fail the step.
		return ""
	}
	return fmt.Sprintf("field %s (%s) stayed green under all %d value perturbations", path, formatLeafExp(path, leafExp, sanitize), tested)
}

// checkValueCoupledToSource lazily perturbs the source observation referenced
// by a compound expect.value action, re-evaluating BOTH value: and matches:
// under every scope name bound to that observation. When matches: is a map or
// list with multiple leaves, each non-any() leaf must reject perturbations
// independently so a strict sibling cannot mask a self-referential leaf.
// Stops as soon as all leaves are proven sensitive (O(depth) memory).
func checkValueCoupledToSource(eng *expr.Engine, snap expr.Scope, valRaw, expRaw, docRaw, baseActual, baseExpected, srcObs any, rebindNames []string, extraCandidates []any) (string, bool) {
	const maxMutations = 256
	rebindDoc := docRaw != nil && valueMentionsIdent(expRaw, "docstring")
	evalExp := func(scCopy expr.Scope) (any, error) {
		if rebindDoc {
			reDoc, err := eng.Eval(docRaw, scCopy)
			if err != nil {
				return nil, err
			}
			scCopy["docstring"] = reDoc
		}
		return eng.Eval(expRaw, scCopy)
	}
	leafPaths := collectNonAnyLeafPaths("$", baseExpected)
	if len(leafPaths) > 1 {
		leafChanged := make(map[string]int, len(leafPaths))
		leafCaught := make(map[string]bool, len(leafPaths))
		total := 0
		visitObservationMutations(srcObs, extraCandidates, func(mutSrc any) bool {
			total++
			if total > maxMutations {
				return false
			}
			scCopy := make(expr.Scope, len(snap)+len(rebindNames))
			maps.Copy(scCopy, snap)
			for _, name := range rebindNames {
				scCopy[name] = mutSrc
			}
			newActual, err := eng.Eval(valRaw, scCopy)
			if err != nil {
				return true
			}
			anyLeafChanged := false
			for _, p := range leafPaths {
				if leafCaught[p] {
					continue
				}
				oldV, oldOK := valueAtMatchPath(baseActual, p)
				newV, newOK := valueAtMatchPath(newActual, p)
				if oldOK != newOK || match.Format(oldV) != match.Format(newV) {
					anyLeafChanged = true
					break
				}
			}
			if !anyLeafChanged {
				return true
			}
			newExp, err := evalExp(scCopy)
			if err != nil {
				return true
			}
			ms := match.Match("$", newExp, newActual)
			for _, p := range leafPaths {
				if leafCaught[p] {
					continue
				}
				exactMismatch := false
				ancestorMismatch := false
				for _, m := range ms {
					if m.Path == p {
						exactMismatch = true
						break
					}
					if m.Path == "$" || strings.HasPrefix(p, m.Path+".") || strings.HasPrefix(p, m.Path+"[") {
						ancestorMismatch = true
					}
				}
				if exactMismatch {
					leafCaught[p] = true
					continue
				}
				// Only count a leaf as "stayed green" when no ancestor container
				// mismatch already rejected the mutation (avoids false ESCAPED on
				// filter/conditional expressions that collapse to [] or null).
				if !ancestorMismatch {
					oldV, oldOK := valueAtMatchPath(baseActual, p)
					newV, newOK := valueAtMatchPath(newActual, p)
					if oldOK != newOK || match.Format(oldV) != match.Format(newV) {
						leafChanged[p]++
					}
				}
			}
			for _, p := range leafPaths {
				if !leafCaught[p] {
					return true
				}
			}
			return false
		})
		for _, p := range leafPaths {
			if !leafCaught[p] && leafChanged[p] > 0 {
				return fmt.Sprintf("leaf %s in expect.value stays green across all %d perturbations of its source observation (self-referential)", p, leafChanged[p]), false
			}
		}
		for _, p := range leafPaths {
			if !leafCaught[p] && total > 0 {
				return fmt.Sprintf("leaf %s did not change across %d sampled perturbations", p, min(total, maxMutations)), true
			}
		}
		return "", false
	}

	total := 0
	tested := 0
	caught := false
	visitObservationMutations(srcObs, extraCandidates, func(mutSrc any) bool {
		total++
		if total > maxMutations {
			return false
		}
		scCopy := make(expr.Scope, len(snap)+len(rebindNames))
		maps.Copy(scCopy, snap)
		for _, name := range rebindNames {
			scCopy[name] = mutSrc
		}
		newActual, err := eng.Eval(valRaw, scCopy)
		if err != nil {
			return true
		}
		if match.Format(newActual) == match.Format(baseActual) {
			return true
		}
		newExp, err := evalExp(scCopy)
		if err != nil {
			// Skip ill-typed perturbation (consistent with testCandidates).
			return true
		}
		tested++
		if ms := match.Match("$", newExp, newActual); len(ms) > 0 {
			caught = true
			return false
		}
		return true
	})
	if caught {
		return "", false
	}
	if tested > 0 {
		return fmt.Sprintf("expect.value stays green across all %d perturbations of its source observation (self-referential)", tested), false
	}
	if total > 0 {
		return fmt.Sprintf("expression output did not change across %d sampled perturbations", min(total, maxMutations)), true
	}
	return "", false
}

func collectNonAnyLeafPaths(path string, exp any) []string {
	switch e := exp.(type) {
	case map[string]any:
		if len(e) == 0 {
			return []string{path}
		}
		keys := make([]string, 0, len(e))
		for k := range e {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var out []string
		for _, k := range keys {
			out = append(out, collectNonAnyLeafPaths(path+"."+k, e[k])...)
		}
		return out
	case []any:
		if len(e) == 0 {
			return []string{path}
		}
		var out []string
		for i, elem := range e {
			out = append(out, collectNonAnyLeafPaths(fmt.Sprintf("%s[%d]", path, i), elem)...)
		}
		return out
	case *match.Matcher:
		if e.Desc == "any()" {
			return nil
		}
		return []string{path}
	default:
		return []string{path}
	}
}

func valueAtMatchPath(root any, path string) (any, bool) {
	if path == "$" {
		return root, true
	}
	rest := strings.TrimPrefix(path, "$")
	cur := root
	for len(rest) > 0 {
		switch rest[0] {
		case '.':
			rest = rest[1:]
			end := strings.IndexAny(rest, ".[")
			var key string
			if end < 0 {
				key, rest = rest, ""
			} else {
				key, rest = rest[:end], rest[end:]
			}
			m, ok := cur.(map[string]any)
			if !ok {
				return nil, false
			}
			cur, ok = m[key]
			if !ok {
				return nil, false
			}
		case '[':
			end := strings.IndexByte(rest, ']')
			if end < 0 {
				return nil, false
			}
			idx, err := strconv.Atoi(rest[1:end])
			if err != nil {
				return nil, false
			}
			list, ok := cur.([]any)
			if !ok || idx < 0 || idx >= len(list) {
				return nil, false
			}
			cur = list[idx]
			rest = rest[end+1:]
		default:
			return nil, false
		}
	}
	return cur, true
}

// visitObservationMutations lazily streams single-leaf mutations (including
// empty container insertions, empty slices, and map key deletions) without
// materializing all mutated copies in memory. Scalar keys are visited before
// nested containers so top-level fields are reached early. Returning false
// from yield stops traversal.
func visitObservationMutations(v any, extraCandidates []any, yield func(any) bool) bool {
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			return yield(map[string]any{"__rapide_mutated__": "__rapide_mutated__"})
		}
		var scalarKeys, containerKeys []string
		for k, val := range x {
			switch val.(type) {
			case map[string]any, []any:
				containerKeys = append(containerKeys, k)
			default:
				scalarKeys = append(scalarKeys, k)
			}
		}
		sort.Strings(scalarKeys)
		sort.Strings(containerKeys)
		ordered := slices.Concat(scalarKeys, containerKeys)
		for _, k := range ordered {
			cont := visitObservationMutations(x[k], extraCandidates, func(mv any) bool {
				cp := cloneMap(x)
				cp[k] = mv
				return yield(cp)
			})
			if !cont {
				return false
			}
			cp := cloneMap(x)
			delete(cp, k)
			if !yield(cp) {
				return false
			}
		}
		return true
	case []any:
		if len(x) == 0 {
			return yield([]any{"__rapide_mutated__"})
		}
		if !yield([]any{}) {
			return false
		}
		if !yield(append(append([]any(nil), x...), x[0])) {
			return false
		}
		if len(x) > 1 {
			if !yield(x[:len(x)-1]) {
				return false
			}
		}
		for i := range x {
			cont := visitObservationMutations(x[i], extraCandidates, func(mv any) bool {
				cp := append([]any(nil), x...)
				cp[i] = mv
				return yield(cp)
			})
			if !cont {
				return false
			}
		}
		return true
	default:
		for _, mv := range perturbScalar(v, extraCandidates) {
			if !yield(mv) {
				return false
			}
		}
		return true
	}
}

func perturbScalar(actual any, extraCandidates []any) []any {
	var out []any
	switch v := actual.(type) {
	case nil:
		out = []any{"__rapide_mutated__", int64(1), true}
	case bool:
		out = []any{!v, "__rapide_mutated__"}
	case int64:
		out = []any{v + 1, v - 1, int64(999999), int64(-999999), int64(0), "__rapide_mutated__"}
	case float64:
		out = []any{v + 1, v - 1, float64(999999), float64(-999999), float64(0), "__rapide_mutated__"}
	case string:
		out = []any{v + "_mutated", "", int64(999999)}
	case []any:
		if len(v) == 0 {
			out = []any{[]any{"__rapide_mutated__"}, "not-a-list"}
		} else {
			out = []any{[]any{}, append(append([]any(nil), v...), "__rapide_mutated__"), "not-a-list"}
		}
	case map[string]any:
		out = []any{map[string]any{}, "not-a-map"}
	default:
		out = []any{nil, "__rapide_mutated__", int64(-999999)}
	}
	for _, c := range extraCandidates {
		if match.Format(c) != match.Format(actual) {
			out = append(out, c)
		}
	}
	return out
}

func cloneMap(m map[string]any) map[string]any {
	cp := make(map[string]any, len(m))
	maps.Copy(cp, m)
	return cp
}
