// Package config loads a system description: .rapide/rapide.yaml, the step
// files next to it in .rapide/steps/, and rapide's built-in steps.
package config

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// FileName is the name of the system description file.
const FileName = "rapide.yaml"

// DirName is the folder that holds a project's rapide files.
const DirName = ".rapide"

// Config is a loaded system description.
type Config struct {
	Path        string // absolute path to rapide.yaml
	Dir         string // folder holding rapide.yaml
	ProjectRoot string // parent of .rapide, or Dir when rapide.yaml is elsewhere
	SUT         *SUT
	Vars        map[string]any
	Types       []*ParamType
	Steps       []*StepDef
}

// SUT describes how to start the system under test.
type SUT struct {
	Command []string
	Workdir string // "" (project root), "fresh" (an empty temp dir), or a path
	Env     map[string]string
	// InheritEnv lists the variables of rapide's environment the SUT starts
	// with, as names or path.Match patterns such as LC_*. Nil passes them all.
	InheritEnv []string
	Port       int // fixed port; 0 picks a free one
	Ready      Ready
	Source     string
}

// Ready says when the SUT is ready to be driven.
type Ready struct {
	Path    string
	Status  int
	Timeout time.Duration
}

// ParamType is a Cucumber Expressions custom parameter type.
type ParamType struct {
	Name   string
	Regexp string
	Source string
}

// StepDef maps a sentence pattern to actions.
type StepDef struct {
	Keyword string // given, when, then or step: documentation only, matching ignores it
	Pattern string // a Cucumber Expression
	Params  []string
	Actions []*Action
	Source  string // file:line, or builtin:line
	Builtin bool
}

// Action is one built-in operation a step runs.
type Action struct {
	Name   string
	Params any
	Source string
}

//go:embed builtin.yaml
var builtinYAML []byte

// Error is a problem in a configuration file, with its position.
type Error struct {
	Source string
	Msg    string
}

func (e *Error) Error() string { return e.Source + ": " + e.Msg }

// Errors is a list of configuration problems.
type Errors []*Error

// Sort orders errors by file, then line.
func (es Errors) Sort() {
	sort.SliceStable(es, func(i, j int) bool {
		fi, li := splitSource(es[i].Source)
		fj, lj := splitSource(es[j].Source)
		if fi != fj {
			return fi < fj
		}
		return li < lj
	})
}

func splitSource(s string) (string, int) {
	i := strings.LastIndex(s, ":")
	if i < 0 {
		return s, 0
	}
	n, err := strconv.Atoi(s[i+1:])
	if err != nil {
		return s, 0
	}
	return s[:i], n
}

func (es Errors) Error() string {
	lines := make([]string, len(es))
	for i, e := range es {
		lines[i] = e.Error()
	}
	return strings.Join(lines, "\n")
}

// Rel returns path relative to the project root, as reports show it.
func (c *Config) Rel(path string) string {
	if rel, err := filepath.Rel(c.ProjectRoot, path); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return path
}

// Find looks for .rapide/rapide.yaml in dir and its parents.
func Find(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		p := filepath.Join(dir, DirName, FileName)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no %s/%s found in this folder or its parents (pass --config)", DirName, FileName)
		}
		dir = parent
	}
}

// Load reads a system description and every step file next to it. On
// problems in the files it returns them as Errors along with what it could
// load; it returns a nil Config only when the file cannot be read.
func Load(path string) (*Config, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	cfg := &Config{Path: abs, Dir: filepath.Dir(abs), Vars: map[string]any{}}
	cfg.ProjectRoot = cfg.Dir
	if filepath.Base(cfg.Dir) == DirName {
		cfg.ProjectRoot = filepath.Dir(cfg.Dir)
	}

	var errs Errors
	l := &loader{cfg: cfg}

	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	l.file(cfg.Rel(abs), data, true)

	stepFiles, _ := filepath.Glob(filepath.Join(cfg.Dir, "steps", "*.yaml"))
	more, _ := filepath.Glob(filepath.Join(cfg.Dir, "steps", "*.yml"))
	stepFiles = append(stepFiles, more...)
	sort.Strings(stepFiles)
	for _, f := range stepFiles {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		l.file(cfg.Rel(f), data, false)
	}

	l.builtin = true
	l.file("builtin", builtinYAML, false)

	errs = append(errs, l.errs...)
	if len(errs) > 0 {
		// The configuration is returned too, so later checks can report their problems at once.
		return cfg, errs
	}
	return cfg, nil
}

type loader struct {
	cfg      *Config
	errs     Errors
	fileName string
	builtin  bool
}

func (l *loader) at(n *yaml.Node) string {
	return fmt.Sprintf("%s:%d", l.fileName, n.Line)
}

func (l *loader) fail(n *yaml.Node, format string, args ...any) {
	l.errs = append(l.errs, &Error{Source: l.at(n), Msg: fmt.Sprintf(format, args...)})
}

func (l *loader) file(name string, data []byte, main bool) {
	l.fileName = name
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		l.errs = append(l.errs, &Error{Source: name, Msg: cleanYAMLError(err)})
		return
	}
	if len(doc.Content) == 0 {
		if main {
			l.errs = append(l.errs, &Error{Source: name, Msg: "file is empty"})
		}
		return
	}
	root := doc.Content[0]
	allowed := []string{"steps", "types"}
	if main {
		allowed = []string{"version", "sut", "vars", "types", "steps"}
	}
	fields := l.mapping(root, allowed)
	if fields == nil {
		return
	}
	if main {
		if v, ok := fields["version"]; ok && v.Value != "0" {
			l.fail(v, "unsupported version %q: this rapide reads version 0", v.Value)
		}
		if n, ok := fields["sut"]; ok {
			l.sut(n)
		}
		if n, ok := fields["vars"]; ok {
			vars, ok := l.value(n).(map[string]any)
			if !ok {
				l.fail(n, "vars must be a map")
			} else {
				l.cfg.Vars = vars
			}
		}
	}
	if n, ok := fields["types"]; ok {
		l.types(n)
	}
	if n, ok := fields["steps"]; ok {
		l.steps(n)
	}
}

// mapping checks that n is a map with only allowed keys and returns its values by key.
func (l *loader) mapping(n *yaml.Node, allowed []string) map[string]*yaml.Node {
	if n.Kind != yaml.MappingNode {
		l.fail(n, "expected a map")
		return nil
	}
	out := map[string]*yaml.Node{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if !contains(allowed, k.Value) {
			l.fail(k, "unknown key %q (expected one of: %s)", k.Value, strings.Join(allowed, ", "))
			continue
		}
		out[k.Value] = v
	}
	return out
}

func (l *loader) sut(n *yaml.Node) {
	f := l.mapping(n, []string{"command", "workdir", "env", "inherit_env", "port", "ready"})
	if f == nil {
		return
	}
	s := &SUT{Source: l.at(n), Env: map[string]string{}, Ready: Ready{Status: 200, Timeout: 30 * time.Second}}
	if c, ok := f["command"]; ok {
		switch c.Kind {
		case yaml.SequenceNode:
			for _, item := range c.Content {
				s.Command = append(s.Command, item.Value)
			}
		case yaml.ScalarNode:
			s.Command = strings.Fields(c.Value)
		}
	}
	if len(s.Command) == 0 {
		l.fail(n, "sut.command is required, e.g. command: [go, run, ./cmd/server]")
	}
	if w, ok := f["workdir"]; ok {
		s.Workdir = w.Value
	}
	if e, ok := f["env"]; ok {
		env, ok := l.value(e).(map[string]any)
		if !ok {
			l.fail(e, "sut.env must be a map of names to values")
		}
		for k, v := range env {
			s.Env[k] = fmt.Sprint(v)
		}
	}
	if ie, ok := f["inherit_env"]; ok {
		s.InheritEnv = []string{}
		if ie.Kind != yaml.SequenceNode {
			l.fail(ie, "sut.inherit_env must be a list of variable names, e.g. [PATH, HOME]")
		}
		for _, item := range ie.Content {
			if _, err := path.Match(item.Value, ""); item.Kind != yaml.ScalarNode || item.Value == "" || err != nil {
				l.fail(item, "sut.inherit_env: %q is not a variable name or pattern (use names, and * or ? as wildcards)", item.Value)
				continue
			}
			s.InheritEnv = append(s.InheritEnv, item.Value)
		}
	}
	if p, ok := f["port"]; ok {
		if err := p.Decode(&s.Port); err != nil {
			l.fail(p, "sut.port must be a number")
		}
	}
	if r, ok := f["ready"]; ok {
		rf := l.mapping(r, []string{"path", "status", "timeout"})
		if rf != nil {
			if p, ok := rf["path"]; ok {
				s.Ready.Path = p.Value
			}
			if st, ok := rf["status"]; ok {
				if err := st.Decode(&s.Ready.Status); err != nil {
					l.fail(st, "ready.status must be a number")
				}
			}
			if t, ok := rf["timeout"]; ok {
				d, err := time.ParseDuration(t.Value)
				if err != nil {
					l.fail(t, "ready.timeout: %v (use a duration such as 30s)", err)
				}
				s.Ready.Timeout = d
			}
		}
	}
	if s.Ready.Path == "" {
		l.fail(n, "sut.ready.path is required: an HTTP path that answers once the SUT is ready, e.g. /health")
	} else if !strings.HasPrefix(s.Ready.Path, "/") {
		l.fail(n, "sut.ready.path must start with /")
	}
	l.cfg.SUT = s
}

func (l *loader) types(n *yaml.Node) {
	if n.Kind != yaml.MappingNode {
		l.fail(n, "types must map type names to regular expressions")
		return
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		l.cfg.Types = append(l.cfg.Types, &ParamType{Name: k.Value, Regexp: v.Value, Source: l.at(k)})
	}
}

var stepKeys = []string{"given", "when", "then", "step"}

func (l *loader) steps(n *yaml.Node) {
	if n.Kind != yaml.SequenceNode {
		l.fail(n, "steps must be a list")
		return
	}
	for _, item := range n.Content {
		f := l.mapping(item, append(append([]string{}, stepKeys...), "params", "do"))
		if f == nil {
			continue
		}
		def := &StepDef{Source: l.at(item), Builtin: l.builtin}
		for _, k := range stepKeys {
			if p, ok := f[k]; ok {
				if def.Keyword != "" {
					l.fail(p, "a step has one of given, when, then or step, not several")
				}
				def.Keyword, def.Pattern = k, p.Value
			}
		}
		if def.Keyword == "" {
			l.fail(item, "a step needs a pattern under given, when, then or step")
			continue
		}
		if p, ok := f["params"]; ok {
			if err := p.Decode(&def.Params); err != nil {
				l.fail(p, "params must be a list of names")
			}
		}
		if d, ok := f["do"]; ok {
			def.Actions = l.actions(d)
		}
		l.cfg.Steps = append(l.cfg.Steps, def)
	}
}

func (l *loader) actions(n *yaml.Node) []*Action {
	if n.Kind != yaml.SequenceNode {
		l.fail(n, "do must be a list of actions, e.g. - http.request: {...}")
		return nil
	}
	var out []*Action
	for _, item := range n.Content {
		if item.Kind != yaml.MappingNode || len(item.Content) != 2 {
			l.fail(item, "each action is a map with exactly one key, the action name, e.g. - http.request: {...}")
			continue
		}
		out = append(out, &Action{
			Name:   item.Content[0].Value,
			Params: l.value(item.Content[1]),
			Source: l.at(item),
		})
	}
	return out
}

// value decodes a node to plain Go values with int64 for integers.
func (l *loader) value(n *yaml.Node) any {
	var v any
	if err := n.Decode(&v); err != nil {
		l.fail(n, "%v", err)
		return nil
	}
	return normalize(v)
}

func normalize(v any) any {
	switch x := v.(type) {
	case int:
		return int64(x)
	case map[string]any:
		for k, item := range x {
			x[k] = normalize(item)
		}
		return x
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[fmt.Sprint(k)] = normalize(item)
		}
		return out
	case []any:
		for i, item := range x {
			x[i] = normalize(item)
		}
		return x
	}
	return v
}

func cleanYAMLError(err error) string {
	var te *yaml.TypeError
	if errors.As(err, &te) {
		return strings.Join(te.Errors, "; ")
	}
	return strings.TrimPrefix(err.Error(), "yaml: ")
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
