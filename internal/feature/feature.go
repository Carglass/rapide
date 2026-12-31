// Package feature reads Gherkin .feature files into runnable scenarios.
package feature

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	gherkin "github.com/cucumber/gherkin/go/v43"
	messages "github.com/cucumber/messages/go/v35"
)

// Scenario is one runnable scenario: a Scenario, or one Examples row of a
// Scenario Outline, with its Background steps included.
type Scenario struct {
	Feature string
	Name    string
	URI     string // path of the .feature file, relative to the base folder
	Line    int
	Example bool // a row of a Scenario Outline's Examples; Line is the row's line
	Tags    []string
	Steps   []*Step
}

// Step is one step of a scenario.
type Step struct {
	Keyword   string // as written, e.g. "Given ", "And "
	Clause    string // effective Gherkin clause: "given", "when", or "then"
	Text      string
	Line      int
	DocString *DocString
	Table     [][]string
}

// DocString is a step's """ argument.
type DocString struct {
	Content   string
	MediaType string
}

// Selector picks scenarios by file and, optionally, line.
type Selector struct {
	Path string
	Line int // 0: every scenario in Path
}

// ParseSelector reads "path" or "path:line".
func ParseSelector(arg string) Selector {
	if i := strings.LastIndex(arg, ":"); i > 0 {
		if n, err := strconv.Atoi(arg[i+1:]); err == nil {
			return Selector{Path: arg[:i], Line: n}
		}
	}
	return Selector{Path: arg}
}

// Load reads every .feature file the selectors name (folders are walked) and
// returns their scenarios in file and line order. URIs are relative to base.
func Load(selectors []Selector, base string) ([]*Scenario, error) {
	type target struct {
		all   bool
		lines map[int]bool
	}
	files := map[string]*target{}
	var order []string
	add := func(path string, line int) {
		t, ok := files[path]
		if !ok {
			t = &target{lines: map[int]bool{}}
			files[path] = t
			order = append(order, path)
		}
		if line == 0 {
			t.all = true
		} else {
			t.lines[line] = true
		}
	}
	for _, sel := range selectors {
		abs, err := filepath.Abs(sel.Path)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(abs)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", sel.Path, err)
		}
		if !info.IsDir() {
			add(abs, sel.Line)
			continue
		}
		err = filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && strings.HasSuffix(p, ".feature") {
				add(p, 0)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(order)

	var out []*Scenario
	var errs []string
	for _, path := range order {
		uri := path
		if rel, err := filepath.Rel(base, path); err == nil && !strings.HasPrefix(rel, "..") {
			uri = rel
		}
		scenarios, err := parseFile(path, uri)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		t := files[path]
		for _, sc := range scenarios {
			if t.all || sc.covers(t.lines) {
				out = append(out, sc)
			}
		}
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(errs, "\n"))
	}
	return out, nil
}

// covers reports whether a scenario is selected by one of the given lines:
// its own line or the line of one of its steps.
func (s *Scenario) covers(lines map[int]bool) bool {
	if lines[s.Line] {
		return true
	}
	for _, st := range s.Steps {
		if lines[st.Line] {
			return true
		}
	}
	return false
}

func parseFile(path, uri string) ([]*Scenario, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ids := &messages.Incrementing{}
	doc, err := gherkin.ParseGherkinDocument(f, ids.NewId)
	if err != nil {
		return nil, fmt.Errorf("%s: %s", uri, strings.ReplaceAll(err.Error(), "\n", "\n  "))
	}
	if doc.Feature == nil {
		return nil, nil
	}
	steps := map[string]*messages.Step{}
	collect := func(ss []*messages.Step) {
		for _, s := range ss {
			steps[s.Id] = s
		}
	}
	for _, child := range doc.Feature.Children {
		if child.Background != nil {
			collect(child.Background.Steps)
		}
		if child.Scenario != nil {
			collect(child.Scenario.Steps)
		}
		if child.Rule != nil {
			for _, rc := range child.Rule.Children {
				if rc.Background != nil {
					collect(rc.Background.Steps)
				}
				if rc.Scenario != nil {
					collect(rc.Scenario.Steps)
				}
			}
		}
	}

	var out []*Scenario
	for _, p := range gherkin.Pickles(*doc, uri, ids.NewId) {
		sc := &Scenario{Feature: doc.Feature.Name, Name: p.Name, URI: uri, Example: len(p.AstNodeIds) > 1}
		if p.Location != nil {
			sc.Line = int(p.Location.Line)
		}
		for _, t := range p.Tags {
			sc.Tags = append(sc.Tags, t.Name)
		}
		clause := "given"
		for _, ps := range p.Steps {
			st := &Step{Text: ps.Text}
			if len(ps.AstNodeIds) > 0 {
				if ast, ok := steps[ps.AstNodeIds[0]]; ok {
					st.Keyword = ast.Keyword
					st.Line = int(ast.Location.Line)
				}
			}
			switch ps.Type {
			case messages.PickleStepType_CONTEXT:
				clause = "given"
			case messages.PickleStepType_ACTION:
				clause = "when"
			case messages.PickleStepType_OUTCOME:
				clause = "then"
			case messages.PickleStepType_UNKNOWN:
				// A step without a keyword of its own, such as *, continues the clause.
			}
			st.Clause = clause
			if ps.Argument != nil {
				if ds := ps.Argument.DocString; ds != nil {
					st.DocString = &DocString{Content: ds.Content, MediaType: ds.MediaType}
				}
				if dt := ps.Argument.DataTable; dt != nil {
					for _, row := range dt.Rows {
						cells := make([]string, len(row.Cells))
						for i, c := range row.Cells {
							cells[i] = c.Value
						}
						st.Table = append(st.Table, cells)
					}
				}
			}
			sc.Steps = append(sc.Steps, st)
		}
		out = append(out, sc)
	}
	return out, nil
}
