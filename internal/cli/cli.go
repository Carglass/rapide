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

const usage = `rapide is a malleable black-box verifier: projects shape how it acts and
observes; the kernel owns expectations, evidence, and verdicts.

Usage:
  rapide run [flags] [paths...]    run scenarios (.feature files, folders, or file:line)
  rapide check [flags] [paths...]  validate config, capabilities, and resolve every step
  rapide prove [flags] [paths...]  prove assertions and declared faults can fail
  rapide steps [flags]             list the step vocabulary
  rapide actions [flags]           list core, bundled, and capability actions with schemas
  rapide schema [--json]           print the system description & capability protocol spec
  rapide version                   print the version

The system description is .rapide/rapide.yaml, looked up from the current folder.

Exit codes: 0 passed, 1 scenario failed or proof escaped, 2 config or undefined step error,
3 participant/SUT failed to start, 130 interrupted.
`

// Main runs the command line and returns the exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return runner.ExitConfig
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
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
// "rapide run features/a.feature --seed 3" works as people expect.
func interleave(args []string) []string {
	boolFlags := map[string]bool{
		"--no-faults": true, "-no-faults": true,
		"--json": true, "-json": true,
		"-h": true, "--help": true,
	}
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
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
	return append(flags, positional...)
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
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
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
