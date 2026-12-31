package report

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/Carglass/rapide/internal/match"
)

// Printer writes the terminal output: one line per scenario as it ends, then
// a block per failure with everything needed to act on it.
type Printer struct {
	W           io.Writer
	Cwd         string // paths are shown relative to it when possible
	ProjectRoot string // report paths are relative to it
	HasSUT      bool   // whether a sut participant ran
}

// Path shows a project-relative path ("file" or "file:line") relative to
// the current directory, or absolute when it lies outside.
func (p *Printer) Path(projectRel string) string {
	if projectRel == "" || strings.HasPrefix(projectRel, "builtin:") {
		return projectRel
	}
	if filepath.IsAbs(projectRel) {
		return p.Abs(projectRel)
	}
	return p.Abs(filepath.Join(p.ProjectRoot, projectRel))
}

// Abs shows an absolute path relative to the current directory when it lies inside.
func (p *Printer) Abs(abs string) string {
	if rel, err := filepath.Rel(p.Cwd, abs); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return abs
}

// Command shows a command with its absolute paths made relative when they can be.
func (p *Printer) Command(command []string) string {
	parts := make([]string, len(command))
	for i, c := range command {
		if filepath.IsAbs(c) {
			c = p.Abs(c)
		}
		parts[i] = c
	}
	return strings.Join(parts, " ")
}

// Header opens the output.
func (p *Printer) Header(r *Report, scenarios int) {
	fmt.Fprintf(p.W, "rapide %s · %s · %d scenario%s · seed %d\n", r.Version, p.Abs(r.Config), scenarios, plural(scenarios), r.Seed)
}

// ParticipantReady reports that a managed participant started and is ready.
func (p *Printer) ParticipantReady(pt *Participant) {
	if pt.URL != "" {
		fmt.Fprintf(p.W, "%-9s %s → %s ready in %s\n", pt.Name, p.Command(pt.Command), pt.URL, Duration(pt.ReadyMS))
		return
	}
	fmt.Fprintf(p.W, "%-9s %s ready in %s\n", pt.Name, p.Command(pt.Command), Duration(pt.ReadyMS))
}

// Blank prints an empty separator line.
func (p *Printer) Blank() {
	fmt.Fprintln(p.W)
}

// ScenarioDone prints one line for a finished scenario.
func (p *Printer) ScenarioDone(s *Scenario) {
	word := map[string]string{Passed: "PASS", Failed: "FAIL", Skipped: "SKIP"}[s.Status]
	suffix := ""
	if len(s.Gaps) > 0 {
		suffix = fmt.Sprintf(" [%d evidence gap%s]", len(s.Gaps), plural(len(s.Gaps)))
	}
	fmt.Fprintf(p.W, "%s  %s (%s)%s\n", word, title(s), Duration(s.DurationMS), suffix)
}

func title(s *Scenario) string {
	t := s.Name
	if s.Example {
		t += fmt.Sprintf(" (example on line %d)", s.Line)
	}
	if s.Feature == "" {
		return t
	}
	return s.Feature + " › " + t
}

// Failure renders the block that explains a failed scenario.
func (p *Printer) Failure(s *Scenario, runDir string) string {
	var b strings.Builder
	row := func(label, text string) {
		lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
		fmt.Fprintf(&b, "  %-9s %s\n", label, lines[0])
		for _, l := range lines[1:] {
			fmt.Fprintf(&b, "  %-9s %s\n", "", l)
		}
	}
	fmt.Fprintf(&b, "FAIL  %s\n", title(s))
	row("scenario", p.Path(fmt.Sprintf("%s:%d", s.URI, s.Line)))
	st := s.FailedStep()
	if st != nil {
		row("step", fmt.Sprintf("%s%s  (%s)", st.Keyword, st.Text, p.Path(fmt.Sprintf("%s:%d", s.URI, st.Line))))
		if st.Definition != "" {
			row("defined", fmt.Sprintf("%s  %s", p.Path(st.Definition), st.Pattern))
		}
		if e := st.Error; e != nil {
			if e.Action != "" {
				row("action", fmt.Sprintf("%s  (%s)", e.Action, p.Path(e.ActionSource)))
			}
			msg := e.Message
			if len(e.Mismatches) > 0 {
				msg += "\n" + match.Summary(e.Mismatches)
			}
			row(e.Kind, msg)
			for _, item := range e.Evidence {
				row(item.Label, item.Value)
			}
		}
	} else if s.Assertions == 0 {
		row("vacuous", "scenario evaluated 0 expectations (add a Then step or an expect: check)")
	}
	if len(s.Artifacts) > 0 {
		paths := make([]string, len(s.Artifacts))
		for i, a := range s.Artifacts {
			paths[i] = p.Abs(filepath.Join(runDir, a))
		}
		row("artifacts", strings.Join(paths, "\n"))
	}
	if len(s.Gaps) > 0 {
		row("gaps", strings.Join(s.Gaps, "\n"))
	}
	if p.HasSUT {
		if len(s.SUTLog) == 0 {
			row("sut log", "(no output while this scenario ran)")
		} else {
			tail := s.SUTLog
			if len(tail) > 10 {
				tail = tail[len(tail)-10:]
			}
			row("sut log", strings.Join(tail, "\n"))
		}
	}
	if s.Timeline != "" {
		row("timeline", p.Abs(filepath.Join(runDir, s.Timeline)))
	}
	return b.String()
}

// Footer closes the output of a run that went through its scenarios.
func (p *Printer) Footer(r *Report, runDir string) {
	var failed []*Scenario
	for _, s := range r.Scenarios {
		if s.Status == Failed {
			failed = append(failed, s)
		}
	}
	for _, s := range failed {
		fmt.Fprintf(p.W, "\n%s", p.Failure(s, runDir))
	}
	parts := []string{fmt.Sprintf("%d passed", r.Summary.Passed)}
	if r.Summary.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", r.Summary.Failed))
	}
	if r.Summary.Skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", r.Summary.Skipped))
	}
	fmt.Fprintf(p.W, "\n%s (%d scenario%s) in %s\n", strings.Join(parts, ", "), r.Summary.Scenarios, plural(r.Summary.Scenarios), Duration(r.DurationMS))
	if len(r.EvidenceGaps) > 0 {
		fmt.Fprintf(p.W, "gaps      %s\n", strings.Join(r.EvidenceGaps, "; "))
	}
	fmt.Fprintf(p.W, "report    %s\n", p.Abs(filepath.Join(runDir, "report.json")))
	if len(failed) > 0 {
		targets := make([]string, len(failed))
		for i, s := range failed {
			targets[i] = p.Path(fmt.Sprintf("%s:%d", s.URI, s.Line))
		}
		fmt.Fprintf(p.W, "rerun     rapide run --seed %d %s\n", r.Seed, strings.Join(targets, " "))
	}
}

// RunError explains a run that could not start.
func (p *Printer) RunError(e *RunError, runDir string) {
	switch e.Kind {
	case "undefined":
		for _, pr := range e.Problems {
			fmt.Fprintf(p.W, "%s  %s  %s\n", strings.ToUpper(pr.Message), p.Path(pr.Source), pr.Text)
			for i, c := range pr.Closest {
				label := ""
				if i == 0 {
					label = "closest"
				}
				fmt.Fprintf(p.W, "  %-8s %s\n", label, c)
			}
			if pr.Snippet != "" {
				fmt.Fprintf(p.W, "  %-8s %s\n", "define", "add under steps: in your system description")
				for l := range strings.SplitSeq(pr.Snippet, "\n") {
					fmt.Fprintf(p.W, "  %-8s   %s\n", "", l)
				}
			}
			fmt.Fprintln(p.W)
		}
		fmt.Fprintf(p.W, "%s: nothing ran\n", e.Message)
	case "sut", "participant":
		heading := "SUT FAILED"
		logLabel := "sut log"
		logFile := "sut.log"
		if e.Participant != "" && e.Participant != "sut" {
			heading = "PARTICIPANT FAILED"
			logLabel = e.Participant + " log"
			logFile = e.Participant + ".log"
		}
		fmt.Fprintf(p.W, "%s  %s\n", heading, e.Message)
		if e.Command != "" {
			fmt.Fprintf(p.W, "  %-9s %s\n", "command", e.Command)
		}
		if len(e.SUTLog) > 0 {
			fmt.Fprintf(p.W, "  %-9s %s\n", logLabel, e.SUTLog[0])
			for _, l := range e.SUTLog[1:] {
				fmt.Fprintf(p.W, "  %-9s %s\n", "", l)
			}
		} else {
			fmt.Fprintf(p.W, "  %-9s %s\n", logLabel, "(no output)")
		}
		if runDir != "" {
			fmt.Fprintf(p.W, "  %-9s %s\n", "log", p.Abs(filepath.Join(runDir, logFile)))
		}
	default:
		fmt.Fprintf(p.W, "CONFIG ERROR\n")
		for _, pr := range e.Problems {
			if pr.Source != "" {
				fmt.Fprintf(p.W, "  %s: %s\n", p.Path(pr.Source), pr.Message)
			} else {
				fmt.Fprintf(p.W, "  %s\n", pr.Message)
			}
		}
		if len(e.Problems) == 0 {
			fmt.Fprintf(p.W, "  %s\n", e.Message)
		}
	}
}

// Duration formats milliseconds for people.
func Duration(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", time.Duration(ms*int64(time.Millisecond)).Seconds())
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
