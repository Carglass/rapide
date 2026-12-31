// Package cli implements the rapide command line.
package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/Carglass/rapide/internal/actions"
	"github.com/Carglass/rapide/internal/capability"
	"github.com/Carglass/rapide/internal/config"
	"github.com/Carglass/rapide/internal/expr"
	"github.com/Carglass/rapide/internal/proxy"
	"github.com/Carglass/rapide/internal/runner"
	"github.com/Carglass/rapide/internal/steps"
)

// version is set at release time with -ldflags "-X github.com/Carglass/rapide/internal/cli.version=v1.2.3".
var version = ""

// Version returns rapide's version.
func Version() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

const usage = `rapide is a malleable black-box verifier with two goals on one kernel:
  - Verify a change: keep the system up in a live session, drive one-off actions, observe or verify.
  - Guard against regressions: run committed Gherkin scenarios locally or in CI.

Verify a change (live session):
  rapide up [flags]                start participants, proxies, and capabilities in a live session
  rapide do <action> [k=v...]      run one action (observe, or verify with --expect/--within/--for)
  rapide step <sentence>           run one Gherkin step definition in the session
  rapide logs [participant]        show live session logs (SUT, participants, or capabilities)
  rapide restart [participant]     restart the SUT (or a named participant, or --all)
  rapide reset                     clear session vars, proxy calls, history, and reset capabilities
  rapide promote [flags]           render the session's verified steps as a Gherkin scenario
  rapide down                      stop the live session and tear down its process tree

Guard against regressions (committed scenarios):
  rapide run [flags] [paths...]    run scenarios (.feature files, folders, or file:line)
  rapide check [flags] [paths...]  validate config, capabilities, and resolve every step
  rapide prove [flags] [paths...]  prove assertions and declared faults can fail

Discover this project:
  rapide status [--json]           orient in one call: project setup, live session state, next commands
  rapide actions [--json]          list core, bundled, and capability actions with schemas
  rapide steps                     list the step vocabulary with file:line sources
  rapide schema [--json]           print the authoring & capability protocol spec
  rapide version                   print the version

The system description is .rapide/rapide.yaml, looked up from the current folder.

Exit codes: 0 passed/ok, 1 verification failed or proof escaped, 2 config/usage/undefined step error,
3 participant/SUT failed to start or crashed, 130 interrupted.
`

// Main runs the command line and returns the exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return runner.ExitConfig
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "status":
		return statusCmd(rest, stdout, stderr)
	case "up":
		return upCmd(rest, stdout, stderr)
	case "do":
		return doCmd(rest, stdout, stderr)
	case "step":
		return stepCmd(rest, stdout, stderr)
	case "logs":
		return logsCmd(rest, stdout, stderr)
	case "restart":
		return restartCmd(rest, stdout, stderr)
	case "reset":
		return resetCmd(rest, stdout, stderr)
	case "promote":
		return promoteCmd(rest, stdout, stderr)
	case "down":
		return downCmd(rest, stdout, stderr)
	case "_serve":
		return serveCmd(rest, stderr)
	case "run", "check":
		return run(cmd, rest, stdout, stderr)
	case "prove":
		return prove(rest, stdout, stderr)
	case "steps":
		return listSteps(rest, stdout, stderr)
	case "actions":
		return listActions(rest, stdout, stderr)
	case "schema":
		return printSchema(rest, stdout, stderr)
	case "version", "--version", "-v":
		fmt.Fprintln(stdout, "rapide", Version())
		return 0
	case "help", "--help", "-h":
		fmt.Fprint(stdout, usage)
		return 0
	}
	fmt.Fprintf(stderr, "unknown command %q\n\n%s", cmd, usage)
	return runner.ExitConfig
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func statusCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rapide status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := fs.String("config", "", "path to rapide.yaml")
	out := fs.String("out", "", "folder for session/run output")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(interleave(args)); err != nil {
		return runner.ExitConfig
	}
	ctx, stop := signalContext()
	defer stop()
	return runner.Status(ctx, runner.StatusOptions{
		ConfigPath: *cfg,
		OutDir:     *out,
		AsJSON:     *asJSON,
		Version:    Version(),
		Stdout:     stdout,
	})
}

func upCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rapide up", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := fs.String("config", "", "path to rapide.yaml")
	out := fs.String("out", "", "folder for session output")
	seed := fs.Int64("seed", 0, "seed for generated values such as uid")
	idle := fs.Duration("idle-timeout", 30*time.Minute, "auto-stop session after this idle duration (0 disables)")
	replace := fs.Bool("replace", false, "stop any existing live session and start a fresh one")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(interleave(args)); err != nil {
		return runner.ExitConfig
	}
	ctx, stop := signalContext()
	defer stop()
	return runner.Up(ctx, runner.UpOptions{
		ConfigPath:  *cfg,
		OutDir:      *out,
		Seed:        *seed,
		IdleTimeout: *idle,
		Replace:     *replace,
		AsJSON:      *asJSON,
		Version:     Version(),
		Stdout:      stdout,
	})
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func doCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rapide do", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := fs.String("config", "", "path to rapide.yaml")
	out := fs.String("out", "", "folder for session output")
	paramsJSON := fs.String("params", "", "action parameters as a JSON object")
	expectRaw := fs.String("expect", "", "expected observation (JSON/YAML subset or CEL matcher)")
	within := fs.String("within", "", "retry until expect matches or deadline elapses (requires --expect)")
	forDur := fs.String("for", "", "quiet window: observation must stay matching (requires --expect)")
	var saves stringSliceFlag
	fs.Var(&saves, "save", "save a value into session state as target=expression (repeatable)")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(interleave(args)); err != nil {
		return runner.ExitConfig
	}
	pos := fs.Args()
	if len(pos) == 0 {
		if *asJSON {
			fmt.Fprintln(stdout, `{"error":"usage: rapide do <action> [key=value...]","exit_code":2}`)
			return runner.ExitConfig
		}
		fmt.Fprintf(stderr, "usage: rapide do <action> [key=value...] [--params JSON] [--expect JSON] [--within 3s] [--for 400ms] [--save k=expr]\nrun `rapide actions` to list available actions\n")
		return runner.ExitConfig
	}
	ctx, stop := signalContext()
	defer stop()
	return runner.Do(ctx, runner.DoOptions{
		ConfigPath: *cfg,
		OutDir:     *out,
		Action:     pos[0],
		KVArgs:     pos[1:],
		ParamsJSON: *paramsJSON,
		ExpectRaw:  *expectRaw,
		Within:     *within,
		For:        *forDur,
		Saves:      saves,
		AsJSON:     *asJSON,
		Version:    Version(),
		Stdout:     stdout,
	})
}

func stepCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rapide step", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := fs.String("config", "", "path to rapide.yaml")
	out := fs.String("out", "", "folder for session output")
	doc := fs.String("doc", "", "optional Gherkin doc string passed to the step")
	docType := fs.String("doc-type", "", "optional doc string media type (e.g. json)")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(interleave(args)); err != nil {
		return runner.ExitConfig
	}
	sentence := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if sentence == "" {
		if *asJSON {
			fmt.Fprintln(stdout, `{"error":"usage: rapide step '<Gherkin step sentence>'","exit_code":2}`)
			return runner.ExitConfig
		}
		fmt.Fprintf(stderr, "usage: rapide step '<Gherkin step sentence>' [--doc '...']\nrun `rapide steps` to list defined steps\n")
		return runner.ExitConfig
	}
	ctx, stop := signalContext()
	defer stop()
	return runner.Step(ctx, runner.StepOptions{
		ConfigPath:   *cfg,
		OutDir:       *out,
		Sentence:     sentence,
		DocString:    *doc,
		DocMediaType: *docType,
		AsJSON:       *asJSON,
		Version:      Version(),
		Stdout:       stdout,
	})
}

func logsCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rapide logs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := fs.String("config", "", "path to rapide.yaml")
	out := fs.String("out", "", "folder for session output")
	tail := fs.Int("tail", 50, "number of recent lines to print (0 for all)")
	all := fs.Bool("all", false, "show logs from all participants and capabilities")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(interleave(args)); err != nil {
		return runner.ExitConfig
	}
	name := ""
	if fs.NArg() > 0 {
		name = fs.Arg(0)
	}
	ctx, stop := signalContext()
	defer stop()
	return runner.Logs(ctx, runner.LogsOptions{
		ConfigPath: *cfg,
		OutDir:     *out,
		Name:       name,
		Tail:       *tail,
		All:        *all,
		AsJSON:     *asJSON,
		Stdout:     stdout,
	})
}

func restartCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rapide restart", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := fs.String("config", "", "path to rapide.yaml")
	out := fs.String("out", "", "folder for session output")
	all := fs.Bool("all", false, "restart all participants, proxies, and capabilities")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(interleave(args)); err != nil {
		return runner.ExitConfig
	}
	name := ""
	if fs.NArg() > 0 {
		name = fs.Arg(0)
	}
	ctx, stop := signalContext()
	defer stop()
	return runner.Restart(ctx, runner.RestartOptions{
		ConfigPath: *cfg,
		OutDir:     *out,
		Name:       name,
		All:        *all,
		AsJSON:     *asJSON,
		Stdout:     stdout,
	})
}

func resetCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rapide reset", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := fs.String("config", "", "path to rapide.yaml")
	out := fs.String("out", "", "folder for session output")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(interleave(args)); err != nil {
		return runner.ExitConfig
	}
	ctx, stop := signalContext()
	defer stop()
	return runner.Reset(ctx, runner.ResetOptions{
		ConfigPath: *cfg,
		OutDir:     *out,
		AsJSON:     *asJSON,
		Stdout:     stdout,
	})
}

func promoteCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rapide promote", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := fs.String("config", "", "path to rapide.yaml")
	out := fs.String("out", "", "folder for session output")
	featureName := fs.String("feature", "", "Gherkin Feature title")
	name := fs.String("name", "", "Gherkin Scenario title")
	outFeature := fs.String("out-feature", "", "write the generated .feature file to this path")
	outSteps := fs.String("out-steps", "", "write any generated custom step definitions YAML to this path")
	force := fs.Bool("force", false, "overwrite existing --out-feature / --out-steps files")
	if err := fs.Parse(interleave(args)); err != nil {
		return runner.ExitConfig
	}
	ctx, stop := signalContext()
	defer stop()
	return runner.Promote(ctx, runner.PromoteOptions{
		ConfigPath:  *cfg,
		OutDir:      *out,
		FeatureName: *featureName,
		Name:        *name,
		OutFeature:  *outFeature,
		OutSteps:    *outSteps,
		Force:       *force,
		Stdout:      stdout,
	})
}

func downCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rapide down", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := fs.String("config", "", "path to rapide.yaml")
	out := fs.String("out", "", "folder for session output")
	if err := fs.Parse(interleave(args)); err != nil {
		return runner.ExitConfig
	}
	ctx, stop := signalContext()
	defer stop()
	return runner.Down(ctx, runner.DownOptions{
		ConfigPath: *cfg,
		OutDir:     *out,
		Stdout:     stdout,
	})
}

func serveCmd(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("rapide _serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := fs.String("config", "", "path to rapide.yaml")
	out := fs.String("out", "", "folder for session output")
	seed := fs.Int64("seed", 0, "seed")
	idle := fs.Duration("idle-timeout", 30*time.Minute, "idle timeout")
	readyFile := fs.String("ready-file", "", "atomic readiness report path")
	if err := fs.Parse(args); err != nil {
		return runner.ExitConfig
	}
	ctx, stop := signalContext()
	defer stop()
	return runner.ServeSession(ctx, runner.ServeOptions{
		ConfigPath:  *cfg,
		OutDir:      *out,
		Seed:        *seed,
		IdleTimeout: *idle,
		ReadyFile:   *readyFile,
		Version:     Version(),
	})
}

func run(cmd string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rapide "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := fs.String("config", "", "path to rapide.yaml (default: .rapide/rapide.yaml in this folder or a parent)")
	tags := fs.String("tags", "", `run only scenarios whose tags match this Cucumber tag expression, e.g. "@smoke and not @wip"`)
	out := fs.String("out", "", "folder for run output (default: out/ next to rapide.yaml)")
	seed := fs.Int64("seed", 0, "seed for generated values such as uid; reuse it to rerun a scenario with the same data")
	if err := fs.Parse(interleave(args)); err != nil {
		return runner.ExitConfig
	}
	ctx, stop := signalContext()
	defer stop()
	return runner.Run(ctx, runner.Options{
		ConfigPath: *cfg,
		Paths:      fs.Args(),
		Tags:       *tags,
		OutDir:     *out,
		Seed:       *seed,
		Check:      cmd == "check",
		Version:    Version(),
		Stdout:     stdout,
	})
}

func prove(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rapide prove", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := fs.String("config", "", "path to rapide.yaml")
	tags := fs.String("tags", "", "Cucumber tag expression")
	out := fs.String("out", "", "folder for baseline run output")
	seed := fs.Int64("seed", 0, "seed for generated values")
	fault := fs.String("fault", "", "run only this declared fault from faults:")
	noFaults := fs.Bool("no-faults", false, "skip declared faults and run observation perturbation only")
	if err := fs.Parse(interleave(args)); err != nil {
		return runner.ExitConfig
	}
	ctx, stop := signalContext()
	defer stop()
	return runner.Prove(ctx, runner.ProveOptions{
		ConfigPath: *cfg,
		Paths:      fs.Args(),
		Tags:       *tags,
		OutDir:     *out,
		Seed:       *seed,
		Fault:      *fault,
		NoFaults:   *noFaults,
		Version:    Version(),
		Stdout:     stdout,
	})
}

// interleave moves flags before positional arguments, so that
// "rapide run features/a.feature --seed 3" or "rapide do http.request path=/health --expect '{...}'" work.
func interleave(args []string) []string {
	boolFlags := map[string]bool{
		"--no-faults": true, "-no-faults": true,
		"--json": true, "-json": true,
		"--all": true, "-all": true,
		"--replace": true, "-replace": true,
		"--force": true, "-force": true,
		"-h": true, "--help": true,
	}
	var flags, positional []string
	var afterSep []string
	hasSep := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			hasSep = true
			afterSep = append(afterSep, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
			if !boolFlags[a] && !strings.Contains(a, "=") && i+1 < len(args) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		positional = append(positional, a)
	}
	out := make([]string, 0, len(flags)+len(positional)+len(afterSep)+1)
	out = append(out, flags...)
	if hasSep {
		out = append(out, "--")
	}
	out = append(out, positional...)
	if hasSep {
		out = append(out, afterSep...)
	}
	return out
}

func listSteps(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rapide steps", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to rapide.yaml")
	if err := fs.Parse(args); err != nil {
		return runner.ExitConfig
	}
	path := *cfgPath
	if path == "" {
		cwd, _ := os.Getwd()
		found, err := config.Find(cwd)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return runner.ExitConfig
		}
		path = found
	}
	cfg, err := config.Load(path)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return runner.ExitConfig
	}
	reg, err := steps.New(cfg)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return runner.ExitConfig
	}
	cwd, _ := os.Getwd()
	for _, d := range reg.Defs() {
		src := d.Source
		if !d.Builtin {
			if rel, err := filepath.Rel(cwd, filepath.Join(cfg.ProjectRoot, src)); err == nil && !strings.HasPrefix(rel, "..") {
				src = rel
			}
		}
		line := fmt.Sprintf("%-5s %s", d.Keyword, d.Pattern)
		if len(d.Params) > 0 {
			line += "   params: " + strings.Join(d.Params, ", ")
		}
		fmt.Fprintf(stdout, "%-40s %s\n", src, line)
	}
	return 0
}

func listActions(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rapide actions", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to rapide.yaml (also loads project capabilities)")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return runner.ExitConfig
	}

	reg := actions.NewRegistry()
	proxy.RegisterAction(reg, map[string]*proxy.Instance{})

	// If a rapide.yaml is specified or discoverable, load its capabilities too.
	explicitConfig := *cfgPath != ""
	path := *cfgPath
	if path == "" {
		cwd, _ := os.Getwd()
		if found, err := config.Find(cwd); err == nil {
			path = found
		}
	}
	if path != "" {
		cfg, cfgErr := config.Load(path)
		if cfg == nil {
			fmt.Fprintln(stderr, cfgErr)
			return runner.ExitConfig
		}
		if cfgErr != nil && explicitConfig {
			fmt.Fprintln(stderr, cfgErr)
			return runner.ExitConfig
		}
		if len(cfg.Capabilities) > 0 {
			engine, err := expr.New()
			if err != nil {
				fmt.Fprintln(stderr, err)
				return runner.ExitConfig
			}
			previewScope, varErr := runner.PreviewBaseScope(cfg, engine)
			if varErr != nil {
				fmt.Fprintln(stderr, varErr)
				return runner.ExitConfig
			}
			ctx, stop := signalContext()
			_, capErrs := capability.Load(ctx, cfg, reg, engine, previewScope)
			interrupted := ctx.Err() != nil
			stop()
			if interrupted {
				return runner.ExitInterrupted
			}
			if len(capErrs) > 0 {
				fmt.Fprintln(stderr, capErrs.Error())
				return runner.ExitConfig
			}
		}
	}

	specs := reg.Specs()
	if *asJSON {
		out := map[string]any{
			"universal_modifiers": actions.UniversalModifiers(),
			"actions":             specs,
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			fmt.Fprintln(stderr, err)
			return runner.ExitConfig
		}
		return 0
	}

	for _, s := range specs {
		kind := "action"
		if s.Observes {
			kind = "observes"
		}
		fmt.Fprintf(stdout, "%s  [%s, %s]\n", s.Name, s.Source, kind)
		if s.Description != "" {
			fmt.Fprintf(stdout, "  %s\n", s.Description)
		}
		if s.Freeform {
			fmt.Fprintf(stdout, "  params: <any target: CEL expression>\n")
		} else if len(s.Params) > 0 {
			fmt.Fprintf(stdout, "  params:\n")
			for _, p := range s.Params {
				req := ""
				if p.Required {
					req = " (required)"
				}
				fmt.Fprintf(stdout, "    - %-12s %-8s%s", p.Name, p.Type, req)
				if p.Description != "" {
					fmt.Fprintf(stdout, "  %s", p.Description)
				}
				fmt.Fprintln(stdout)
			}
		}
		if s.Returns != "" {
			fmt.Fprintf(stdout, "  returns: %s\n", s.Returns)
		}
		if s.Observes {
			fmt.Fprintf(stdout, "  modifiers: expect, within, for, save\n")
		}
		fmt.Fprintln(stdout)
	}
	return 0
}
