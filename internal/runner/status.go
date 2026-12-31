package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Carglass/rapide/internal/config"
	"github.com/Carglass/rapide/internal/feature"
	"github.com/Carglass/rapide/internal/report"
)

// StatusOptions configures `rapide status`.
type StatusOptions struct {
	ConfigPath string
	OutDir     string
	AsJSON     bool
	Version    string
	Stdout     io.Writer
}

// ProjectStatus summarizes the project's rapide setup and any active live session
// in a single fast call so a coding agent can orient itself before acting.
type ProjectStatus struct {
	Version      string                `json:"rapide_version"`
	Config       string                `json:"config"`
	ProjectRoot  string                `json:"project_root"`
	ConfigError  string                `json:"config_error,omitempty"`
	FeatureError string                `json:"feature_error,omitempty"`
	SessionError string                `json:"session_error,omitempty"`
	Session      *SessionStatus        `json:"session"`
	Participants []DeclaredParticipant `json:"participants,omitempty"`
	Proxies      []DeclaredProxy       `json:"proxies,omitempty"`
	Capabilities []string              `json:"capabilities,omitempty"`
	Vars         []string              `json:"vars,omitempty"`
	Faults       []string              `json:"faults,omitempty"`
	SampleSteps  []string              `json:"sample_steps,omitempty"`
	ProjectSteps int                   `json:"project_steps"`
	BuiltinSteps int                   `json:"builtin_steps"`
	Scenarios    int                   `json:"scenarios"`
	FeatureFiles int                   `json:"feature_files"`
}

// DeclaredParticipant summarizes one participant declared in rapide.yaml.
type DeclaredParticipant struct {
	Name  string `json:"name"`
	Role  string `json:"role"`
	Ready string `json:"ready"`
}

// DeclaredProxy summarizes one proxy declared in rapide.yaml.
type DeclaredProxy struct {
	Name   string `json:"name"`
	Target string `json:"target"`
}

// Status prints an instant overview of the project's rapide configuration and
// any running live session.
func Status(ctx context.Context, o StatusOptions) int {
	cwd, _ := os.Getwd()
	if o.ConfigPath == "" {
		if _, err := config.Find(cwd); err != nil {
			if o.AsJSON {
				_ = encodeJSONOut(o.Stdout, map[string]any{
					"error":     err.Error(),
					"hint":      "create .rapide/rapide.yaml (run `rapide schema` for the format)",
					"exit_code": ExitConfig,
				})
				return ExitConfig
			}
			fmt.Fprintf(o.Stdout, "NO SYSTEM DESCRIPTION\n  %v\n  run `rapide schema` to see the .rapide/rapide.yaml format and capability protocol\n", err)
			return ExitConfig
		}
	}

	t, code := resolveSessionTarget(o.ConfigPath, o.OutDir, cwd, o.Stdout, o.AsJSON, true)
	if code != ExitPassed {
		return code
	}

	ps := buildProjectStatus(ctx, o.Version, t)
	exitCode := ExitPassed
	if ps.ConfigError != "" || ps.FeatureError != "" {
		exitCode = ExitConfig
	}
	if o.AsJSON {
		_ = encodeJSONOut(o.Stdout, ps)
		return exitCode
	}
	renderProjectStatus(t.out, ps)
	return exitCode
}

func buildProjectStatus(ctx context.Context, version string, t sessionTarget) *ProjectStatus {
	ps := &ProjectStatus{
		Version:     version,
		Config:      t.cfgPath,
		ProjectRoot: t.cfg.ProjectRoot,
	}
	if t.cfgErr != nil {
		ps.ConfigError = t.cfgErr.Error()
	}
	for _, p := range t.cfg.Participants {
		ps.Participants = append(ps.Participants, DeclaredParticipant{
			Name:  p.Name,
			Role:  p.Role,
			Ready: readySummary(p.Ready),
		})
	}
	for _, prx := range t.cfg.Proxies {
		ps.Proxies = append(ps.Proxies, DeclaredProxy{Name: prx.Name, Target: prx.Target})
	}
	for _, c := range t.cfg.Capabilities {
		ps.Capabilities = append(ps.Capabilities, c.Name)
	}
	for k := range t.cfg.Vars {
		ps.Vars = append(ps.Vars, k)
	}
	sort.Strings(ps.Vars)
	for _, f := range t.cfg.Faults {
		ps.Faults = append(ps.Faults, f.Name)
	}
	for _, st := range t.cfg.Steps {
		if st.Builtin {
			ps.BuiltinSteps++
			continue
		}
		ps.ProjectSteps++
		if len(ps.SampleSteps) < 3 {
			ps.SampleSteps = append(ps.SampleSteps, fmt.Sprintf("%s %s", st.Keyword, st.Pattern))
		}
	}
	files, scenarios, featErr := countFeatures(t.cfg)
	ps.FeatureFiles = files
	ps.Scenarios = scenarios
	if featErr != nil {
		ps.FeatureError = featErr.Error()
	}
	probe := probeSession(ctx, t.outBase, t.cfgPath)
	switch {
	case probe.active:
		ps.Session = probe.status
	case probe.err != nil:
		ps.Session = &SessionStatus{Running: probe.exitCode == ExitSUT && probe.state != nil, Busy: probe.exitCode == ExitSUT}
		ps.SessionError = probe.err.Error()
	default:
		ps.Session = &SessionStatus{Running: false}
	}
	return ps
}

func readySummary(r config.Ready) string {
	switch r.Kind {
	case "http":
		return fmt.Sprintf("http %s (%d)", r.Path, r.Status)
	case "tcp":
		if r.TCP != "" {
			return "tcp " + r.TCP
		}
		return "tcp"
	case "command":
		return "command"
	default:
		return "none"
	}
}

func countFeatures(cfg *config.Config) (files, scenarios int, err error) {
	dir := filepath.Join(cfg.Dir, "features")
	if _, statErr := os.Stat(dir); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, statErr
	}
	loaded, err := feature.Load([]feature.Selector{{Path: dir}}, cfg.ProjectRoot)
	if err != nil {
		return 0, 0, err
	}
	seen := map[string]bool{}
	for _, sc := range loaded {
		seen[sc.URI] = true
	}
	return len(seen), len(loaded), nil
}

func renderProjectStatus(out *report.Printer, ps *ProjectStatus) {
	fmt.Fprintf(out.W, "rapide %s · %s\n", ps.Version, out.Abs(ps.Config))
	if ps.ConfigError != "" {
		fmt.Fprintf(out.W, "config    ERROR: %s (run `rapide check` for details)\n", firstLineStr(ps.ConfigError))
	}
	if ps.FeatureError != "" {
		fmt.Fprintf(out.W, "features  ERROR: %s\n", firstLineStr(ps.FeatureError))
	}
	switch {
	case ps.SessionError != "":
		fmt.Fprintf(out.W, "session   %s\n", ps.SessionError)
		renderDeclaredProject(out, ps)
	case ps.Session != nil && ps.Session.Running:
		renderLiveSessionStatus(out, ps.Session)
	default:
		fmt.Fprintf(out.W, "session   not running\n")
		renderDeclaredProject(out, ps)
	}
	fmt.Fprintf(out.W, "suite     %d scenario%s in %d feature file%s · %d project step%s (%d built-in)",
		ps.Scenarios, plural(ps.Scenarios),
		ps.FeatureFiles, plural(ps.FeatureFiles),
		ps.ProjectSteps, plural(ps.ProjectSteps),
		ps.BuiltinSteps,
	)
	if len(ps.Faults) > 0 {
		fmt.Fprintf(out.W, " · %d fault%s (%s)", len(ps.Faults), plural(len(ps.Faults)), strings.Join(ps.Faults, ", "))
	}
	fmt.Fprintln(out.W)
	if len(ps.SampleSteps) > 0 {
		fmt.Fprintf(out.W, "steps     %s\n", strings.Join(ps.SampleSteps, " · "))
	}
	renderNextCommands(out, ps)
}

func renderLiveSessionStatus(out *report.Printer, st *SessionStatus) {
	busyTag := ""
	if st.Busy {
		busyTag = " · busy"
	}
	fmt.Fprintf(out.W, "session   running%s · id %s · pid %d · up %s · seed %d\n",
		busyTag, st.SessionID, st.PID, report.Duration(st.UptimeMS), st.Seed)
	if st.ConfigStale {
		fmt.Fprintf(out.W, "  note      rapide.yaml changed since session started; run `rapide up --replace` to reload\n")
	}
	for _, p := range st.Participants {
		state := "alive"
		if !p.Alive {
			code := 0
			if p.ExitCode != nil {
				code = *p.ExitCode
			}
			state = fmt.Sprintf("EXITED (%d)", code)
		}
		if p.URL != "" {
			fmt.Fprintf(out.W, "  %-9s [%s, %s] %s\n", p.Name, p.Role, state, p.URL)
		} else {
			fmt.Fprintf(out.W, "  %-9s [%s, %s]\n", p.Name, p.Role, state)
		}
	}
	for _, prx := range st.Proxies {
		fmt.Fprintf(out.W, "  proxy     %s → %s (target %s)\n", prx.Name, prx.URL, prx.Target)
	}
	for _, c := range st.Capabilities {
		fmt.Fprintf(out.W, "  cap       %s (%s): %s\n", c.Name, c.Lifecycle, strings.Join(c.Actions, ", "))
	}
	if len(st.SavedVars) > 0 {
		fmt.Fprintf(out.W, "  vars      %s\n", strings.Join(st.SavedVars, ", "))
	}
	fmt.Fprintf(out.W, "  history   %d action%s (%d verified, %d observed)\n",
		st.HistoryCount, plural(st.HistoryCount), st.VerifiedCount, st.ObservedCount)
	fmt.Fprintf(out.W, "  timeline  %s\n", out.Abs(st.Timeline))
}

func renderDeclaredProject(out *report.Printer, ps *ProjectStatus) {
	switch {
	case len(ps.Participants) > 0:
		parts := make([]string, len(ps.Participants))
		for i, p := range ps.Participants {
			parts[i] = fmt.Sprintf("%s (%s, ready: %s)", p.Name, p.Role, p.Ready)
		}
		fmt.Fprintf(out.W, "services  %s\n", strings.Join(parts, "; "))
	case len(ps.Proxies) == 0:
		fmt.Fprintf(out.W, "services  none (one-shot `rapide do` works without `rapide up`)\n")
	default:
		fmt.Fprintf(out.W, "services  none (proxies require `rapide up`)\n")
	}
	if len(ps.Proxies) > 0 {
		names := make([]string, len(ps.Proxies))
		for i, p := range ps.Proxies {
			names[i] = p.Name
		}
		fmt.Fprintf(out.W, "proxies   %s\n", strings.Join(names, ", "))
	}
	if len(ps.Capabilities) > 0 {
		fmt.Fprintf(out.W, "caps      %s (run `rapide actions` for schemas)\n", strings.Join(ps.Capabilities, ", "))
	}
	if len(ps.Vars) > 0 {
		fmt.Fprintf(out.W, "vars      %s\n", strings.Join(ps.Vars, ", "))
	}
}

func renderNextCommands(out *report.Printer, ps *ProjectStatus) {
	fmt.Fprintln(out.W)
	switch {
	case ps.Session != nil && ps.Session.Running:
		fmt.Fprintf(out.W, "verify a change:\n")
		fmt.Fprintf(out.W, "  rapide do <action> [key=value...] [--expect JSON] [--within 3s]\n")
		fmt.Fprintf(out.W, "  rapide step '<sentence>'\n")
		fmt.Fprintf(out.W, "  rapide logs | rapide restart | rapide reset | rapide promote | rapide down\n")
	case len(ps.Participants) > 0 || len(ps.Proxies) > 0:
		fmt.Fprintf(out.W, "verify a change:\n")
		fmt.Fprintf(out.W, "  rapide up                       start participants, proxies, and capabilities\n")
		fmt.Fprintf(out.W, "  rapide do <action> [k=v...]     observe or verify with --expect\n")
	default:
		fmt.Fprintf(out.W, "verify a change:\n")
		fmt.Fprintf(out.W, "  rapide do <action> [k=v...] [--expect JSON]\n")
	}
	fmt.Fprintf(out.W, "guard regressions:\n")
	fmt.Fprintf(out.W, "  rapide run                      execute all %d scenario%s\n", ps.Scenarios, plural(ps.Scenarios))
	fmt.Fprintf(out.W, "  rapide check | rapide prove | rapide actions | rapide steps\n")
}

func firstLineStr(s string) string {
	if line, _, ok := strings.Cut(s, "\n"); ok {
		return line
	}
	return s
}
