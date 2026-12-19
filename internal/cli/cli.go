// Package cli implements the rapide command line.
package cli

import (
	"context"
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
	"github.com/Carglass/rapide/internal/config"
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

const usage = `rapide runs Gherkin scenarios against a system treated as a black box.

Usage:
  rapide run [flags] [paths...]    run scenarios (paths: .feature files or folders, file:line selects one scenario)
  rapide check [flags] [paths...]  load everything and resolve every step, without running anything
  rapide steps [flags]             list the step definitions
  rapide actions                   list the built-in actions
  rapide version                   print the version

The system description is .rapide/rapide.yaml, looked up from the current folder.

Exit codes: 0 passed, 1 a scenario failed, 2 configuration error or undefined step,
3 the system under test did not start, 130 interrupted.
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
	case "steps":
		return listSteps(rest, stdout, stderr)
	case "actions":
		fmt.Fprintln(stdout, strings.Join(actions.Names(), "\n"))
		return 0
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

// interleave moves flags before positional arguments, so that
// "rapide run features/a.feature --seed 3" works as people expect.
func interleave(args []string) []string {
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
			if !strings.Contains(a, "=") && i+1 < len(args) {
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
