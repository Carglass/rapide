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
	Path         string   // absolute path to rapide.yaml
	Dir          string   // folder holding rapide.yaml
	ProjectRoot  string   // parent of .rapide, or Dir when rapide.yaml is elsewhere
	StepFiles    []string // absolute paths to loaded .rapide/steps/*.yaml files
	SUT          *Participant
	Participants []*Participant
	Proxies      []*Proxy
	Capabilities []*Capability
	Faults       []*Fault
	Vars         map[string]any
	Types        []*ParamType
	Steps        []*StepDef
}

// Participant describes a managed long-lived process supervised by rapide
// (the system under test, a stateful mock, an SDK actor, a database, etc.).
type Participant struct {
	Name       string
	Role       string // "sut" or "service"
	Command    []string
	Workdir    string // "" (project root), "fresh" (empty temp dir), or a path
	Env        map[string]string
	InheritEnv []string // nil inherits all; non-nil is an explicit allowlist of names/globs
	Port       int      // fixed port; 0 allocates a free port when AllocatePort is true
	NeedPort   bool     // allocate a loopback port (true for sut, or when port/http/tcp ready is used)
	Ready      Ready
	Source     string
}

// Ready says when a managed participant is ready to be driven.
type Ready struct {
	Kind    string        // "http", "tcp", "command", or "none"
	Path    string        // for Kind == "http"
	Status  int           // for Kind == "http" (default 200)
	TCP     string        // optional host:port for Kind == "tcp"; empty uses 127.0.0.1:<port>
	Command []string      // for Kind == "command"
	Timeout time.Duration // default 30s
}

// Proxy describes a thin kernel-owned HTTP recording proxy sitting in front of
// a target URL (e.g. a stateful mock participant or external endpoint).
type Proxy struct {
	Name   string
	Target string // CEL-templated URL, e.g. "{{ participants.oidc.url }}"
	Port   int    // 0 picks a free loopback port
	Source string
}

// Capability describes a project-local executable speaking rapide's stdio
// JSON-RPC 2.0 capability protocol.
type Capability struct {
	Name       string
	Command    []string
	Workdir    string // "" (project root), "fresh", or a path
	Env        map[string]string
	InheritEnv []string
	Timeout    time.Duration // default 30s
	Source     string
}

// Fault declares an injectable defect that rapide prove verifies is caught.
type Fault struct {
	Name       string
	Env        map[string]string
	ExpectFail []string // optional scenario names that must fail
	Source     string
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

// Action is one operation a step runs (core, bundled, or project capability).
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
func (c *Config) Rel(p string) string {
	if rel, err := filepath.Rel(c.ProjectRoot, p); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return p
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
func Load(cfgPath string) (*Config, error) {
	abs, err := filepath.Abs(cfgPath)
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
	cfg.StepFiles = stepFiles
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
		allowed = []string{"version", "sut", "participants", "proxies", "capabilities", "faults", "vars", "types", "steps"}
	}
	fields := l.mapping(root, allowed)
	if fields == nil {
		return
	}
	if main {
		if v, ok := fields["version"]; ok && v.Value != "0" {
			l.fail(v, "unsupported version %q: this rapide reads version 0", v.Value)
		}
		if n, ok := fields["participants"]; ok {
			l.participants(n)
		}
		if n, ok := fields["sut"]; ok {
			if l.hasParticipant("sut") {
				l.fail(n, "sut cannot be set when participants.sut is also defined")
			} else if p := l.participant("sut", "sut", n, true); p != nil {
				l.cfg.SUT = p
				l.cfg.Participants = append(l.cfg.Participants, p)
			}
		}
		if n, ok := fields["proxies"]; ok {
			l.proxies(n)
		}
		if n, ok := fields["capabilities"]; ok {
			l.capabilities(n)
		}
		if n, ok := fields["faults"]; ok {
			l.faults(n)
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

func (l *loader) hasParticipant(name string) bool {
	for _, p := range l.cfg.Participants {
		if p.Name == name {
			return true
		}
	}
	return false
}

func resolveAlias(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	return n
}

// mapping checks that n is a map with only allowed keys and returns its values by key.
func (l *loader) mapping(n *yaml.Node, allowed []string) map[string]*yaml.Node {
	n = resolveAlias(n)
	if n.Kind != yaml.MappingNode {
		l.fail(n, "expected a map")
		return nil
	}
	out := map[string]*yaml.Node{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], resolveAlias(n.Content[i+1])
		if !contains(allowed, k.Value) {
			l.fail(k, "unknown key %q (expected one of: %s)", k.Value, strings.Join(allowed, ", "))
			continue
		}
		out[k.Value] = v
	}
	return out
}

func validIdent(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func (l *loader) participants(n *yaml.Node) {
	n = resolveAlias(n)
	if n.Kind != yaml.MappingNode {
		l.fail(n, "participants must map names to participant specs")
		return
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], resolveAlias(n.Content[i+1])
		if !validIdent(k.Value) {
			l.fail(k, "participant name %q must contain only letters, digits, _ or -", k.Value)
			continue
		}
		if seen[k.Value] {
			l.fail(k, "duplicate participant %q", k.Value)
			continue
		}
		seen[k.Value] = true
		role := "service"
		if k.Value == "sut" {
			role = "sut"
		}
		if p := l.participant(k.Value, role, v, false); p != nil {
			l.cfg.Participants = append(l.cfg.Participants, p)
			if p.Name == "sut" {
				l.cfg.SUT = p
			}
		}
	}
}

func (l *loader) participant(name, defaultRole string, n *yaml.Node, isSUTSugar bool) *Participant {
	allowed := []string{"command", "workdir", "env", "inherit_env", "port", "ready"}
	if !isSUTSugar {
		allowed = append(allowed, "role")
	}
	f := l.mapping(n, allowed)
	if f == nil {
		return nil
	}
	prefix := "participants." + name
	if isSUTSugar {
		prefix = "sut"
	}
	p := &Participant{
		Name:     name,
		Role:     defaultRole,
		Source:   l.at(n),
		Env:      map[string]string{},
		NeedPort: isSUTSugar,
		Ready:    Ready{Kind: "none", Status: 200, Timeout: 30 * time.Second},
	}
	if r, ok := f["role"]; ok {
		if r.Value != "sut" && r.Value != "service" {
			l.fail(r, "%s.role must be sut or service, got %q", prefix, r.Value)
		} else {
			p.Role = r.Value
		}
	}
	if c, ok := f["command"]; ok {
		p.Command = decodeCommand(c)
	}
	if len(p.Command) == 0 {
		l.fail(n, "%s.command is required, e.g. command: [go, run, ./cmd/server]", prefix)
	}
	if w, ok := f["workdir"]; ok {
		p.Workdir = w.Value
	}
	if e, ok := f["env"]; ok {
		env, ok := l.value(e).(map[string]any)
		if !ok {
			l.fail(e, "%s.env must be a map of names to values", prefix)
		}
		for k, v := range env {
			p.Env[k] = fmt.Sprint(v)
		}
	}
	if ie, ok := f["inherit_env"]; ok {
		p.InheritEnv = l.inheritEnv(prefix+".inherit_env", ie)
	}
	if portNode, ok := f["port"]; ok {
		p.NeedPort = true
		if portNode.Value != "auto" {
			if err := portNode.Decode(&p.Port); err != nil {
				l.fail(portNode, "%s.port must be a number or \"auto\"", prefix)
			}
		}
	}
	if r, ok := f["ready"]; ok {
		l.ready(prefix, p, r)
	} else if isSUTSugar {
		l.fail(n, "sut.ready.path is required (or set ready.tcp, ready.command, or ready.none: true)")
	}
	return p
}

func (l *loader) ready(prefix string, p *Participant, r *yaml.Node) {
	rf := l.mapping(r, []string{"path", "status", "tcp", "command", "none", "timeout"})
	if rf == nil {
		return
	}
	if t, ok := rf["timeout"]; ok {
		d, err := time.ParseDuration(t.Value)
		if err != nil || d <= 0 {
			l.fail(t, "ready.timeout must be a positive duration such as 30s")
		} else {
			p.Ready.Timeout = d
		}
	}
	if st, ok := rf["status"]; ok {
		if err := st.Decode(&p.Ready.Status); err != nil {
			l.fail(st, "ready.status must be a number")
		}
	}
	modes := 0
	if pathNode, ok := rf["path"]; ok {
		modes++
		p.Ready.Kind = "http"
		p.Ready.Path = pathNode.Value
		p.NeedPort = true
		if !strings.HasPrefix(p.Ready.Path, "/") {
			l.fail(r, "%s.ready.path must start with /", prefix)
		}
	}
	if tcpNode, ok := rf["tcp"]; ok {
		if tcpNode.Tag == "!!bool" {
			var b bool
			_ = tcpNode.Decode(&b)
			if b {
				modes++
				p.Ready.Kind = "tcp"
				p.NeedPort = true
			}
		} else {
			modes++
			p.Ready.Kind = "tcp"
			p.Ready.TCP = tcpNode.Value
		}
	}
	if cmdNode, ok := rf["command"]; ok {
		modes++
		p.Ready.Kind = "command"
		p.Ready.Command = decodeCommand(cmdNode)
		if len(p.Ready.Command) == 0 {
			l.fail(cmdNode, "%s.ready.command cannot be empty", prefix)
		}
	}
	if noneNode, ok := rf["none"]; ok {
		var b bool
		if err := noneNode.Decode(&b); err != nil {
			l.fail(noneNode, "%s.ready.none must be true or false", prefix)
		} else if b {
			modes++
			p.Ready.Kind = "none"
		}
	}
	if modes > 1 {
		l.fail(r, "%s.ready: pick only one of path, tcp, command, or none", prefix)
	}
	if modes == 0 && prefix == "sut" {
		l.fail(r, "sut.ready.path is required: an HTTP path that answers once the SUT is ready, e.g. /health")
	}
}

func (l *loader) proxies(n *yaml.Node) {
	n = resolveAlias(n)
	if n.Kind != yaml.MappingNode {
		l.fail(n, "proxies must map names to proxy specs")
		return
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], resolveAlias(n.Content[i+1])
		if !validIdent(k.Value) {
			l.fail(k, "proxy name %q must contain only letters, digits, _ or -", k.Value)
			continue
		}
		if seen[k.Value] {
			l.fail(k, "duplicate proxy %q", k.Value)
			continue
		}
		seen[k.Value] = true
		f := l.mapping(v, []string{"target", "port"})
		if f == nil {
			continue
		}
		pr := &Proxy{Name: k.Value, Source: l.at(v)}
		if t, ok := f["target"]; ok {
			pr.Target = t.Value
		}
		if pr.Target == "" {
			l.fail(v, "proxies.%s.target is required, e.g. \"{{ participants.oidc.url }}\"", k.Value)
		}
		if p, ok := f["port"]; ok {
			if err := p.Decode(&pr.Port); err != nil {
				l.fail(p, "proxies.%s.port must be a number", k.Value)
			}
		}
		l.cfg.Proxies = append(l.cfg.Proxies, pr)
	}
}

func (l *loader) capabilities(n *yaml.Node) {
	n = resolveAlias(n)
	if n.Kind != yaml.MappingNode {
		l.fail(n, "capabilities must map names to capability specs")
		return
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], resolveAlias(n.Content[i+1])
		if !validIdent(k.Value) {
			l.fail(k, "capability name %q must contain only letters, digits, _ or -", k.Value)
			continue
		}
		if seen[k.Value] {
			l.fail(k, "duplicate capability %q", k.Value)
			continue
		}
		seen[k.Value] = true
		f := l.mapping(v, []string{"command", "workdir", "env", "inherit_env", "timeout"})
		if f == nil {
			continue
		}
		c := &Capability{
			Name:    k.Value,
			Env:     map[string]string{},
			Timeout: 30 * time.Second,
			Source:  l.at(v),
		}
		if cmd, ok := f["command"]; ok {
			c.Command = decodeCommand(cmd)
		}
		if len(c.Command) == 0 {
			l.fail(v, "capabilities.%s.command is required", k.Value)
		}
		if w, ok := f["workdir"]; ok {
			c.Workdir = w.Value
		}
		if e, ok := f["env"]; ok {
			env, ok := l.value(e).(map[string]any)
			if !ok {
				l.fail(e, "capabilities.%s.env must be a map of names to values", k.Value)
			}
			for ek, ev := range env {
				c.Env[ek] = fmt.Sprint(ev)
			}
		}
		if ie, ok := f["inherit_env"]; ok {
			c.InheritEnv = l.inheritEnv("capabilities."+k.Value+".inherit_env", ie)
		}
		if t, ok := f["timeout"]; ok {
			d, err := time.ParseDuration(t.Value)
			if err != nil || d <= 0 {
				l.fail(t, "capabilities.%s.timeout must be a positive duration such as 30s", k.Value)
			} else {
				c.Timeout = d
			}
		}
		l.cfg.Capabilities = append(l.cfg.Capabilities, c)
	}
}

func (l *loader) faults(n *yaml.Node) {
	n = resolveAlias(n)
	if n.Kind != yaml.SequenceNode {
		l.fail(n, "faults must be a list of fault definitions")
		return
	}
	seen := map[string]bool{}
	for _, item := range n.Content {
		item = resolveAlias(item)
		f := l.mapping(item, []string{"name", "env", "expect_fail"})
		if f == nil {
			continue
		}
		fl := &Fault{Env: map[string]string{}, Source: l.at(item)}
		if nm, ok := f["name"]; ok {
			fl.Name = nm.Value
		}
		if fl.Name == "" {
			l.fail(item, "fault.name is required")
		} else if !validIdent(fl.Name) {
			l.fail(item, "fault name %q must contain only letters, digits, _ or -", fl.Name)
		} else if seen[fl.Name] {
			l.fail(item, "duplicate fault %q", fl.Name)
		} else {
			seen[fl.Name] = true
		}
		if e, ok := f["env"]; ok {
			env, ok := l.value(e).(map[string]any)
			if !ok {
				l.fail(e, "fault %q: env must be a map of names to values", fl.Name)
			}
			for k, v := range env {
				fl.Env[k] = fmt.Sprint(v)
			}
		}
		if len(fl.Env) == 0 {
			l.fail(item, "fault %q: env is required (the environment variables that inject the fault)", fl.Name)
		}
		if ef, ok := f["expect_fail"]; ok {
			if err := ef.Decode(&fl.ExpectFail); err != nil {
				l.fail(ef, "fault %q: expect_fail must be a list of scenario names", fl.Name)
			}
		}
		l.cfg.Faults = append(l.cfg.Faults, fl)
	}
}

func (l *loader) inheritEnv(field string, ie *yaml.Node) []string {
	ie = resolveAlias(ie)
	out := []string{}
	if ie.Kind != yaml.SequenceNode {
		l.fail(ie, "%s must be a list of variable names, e.g. [PATH, HOME]", field)
		return out
	}
	for _, item := range ie.Content {
		item = resolveAlias(item)
		if _, err := path.Match(item.Value, ""); item.Kind != yaml.ScalarNode || item.Value == "" || err != nil {
			l.fail(item, "%s: %q is not a variable name or pattern (use names, and * or ? as wildcards)", field, item.Value)
			continue
		}
		out = append(out, item.Value)
	}
	return out
}

func decodeCommand(c *yaml.Node) []string {
	c = resolveAlias(c)
	switch c.Kind {
	case yaml.SequenceNode:
		out := make([]string, 0, len(c.Content))
		for _, item := range c.Content {
			out = append(out, resolveAlias(item).Value)
		}
		return out
	case yaml.ScalarNode:
		return strings.Fields(c.Value)
	}
	return nil
}

func (l *loader) types(n *yaml.Node) {
	n = resolveAlias(n)
	if n.Kind != yaml.MappingNode {
		l.fail(n, "types must map type names to regular expressions")
		return
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], resolveAlias(n.Content[i+1])
		l.cfg.Types = append(l.cfg.Types, &ParamType{Name: k.Value, Regexp: v.Value, Source: l.at(k)})
	}
}

var stepKeys = []string{"given", "when", "then", "step"}

func (l *loader) steps(n *yaml.Node) {
	n = resolveAlias(n)
	if n.Kind != yaml.SequenceNode {
		l.fail(n, "steps must be a list")
		return
	}
	for _, item := range n.Content {
		item = resolveAlias(item)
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
	n = resolveAlias(n)
	if n.Kind != yaml.SequenceNode {
		l.fail(n, "do must be a list of actions, e.g. - http.request: {...}")
		return nil
	}
	var out []*Action
	for _, item := range n.Content {
		item = resolveAlias(item)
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
