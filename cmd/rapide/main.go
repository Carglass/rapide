// Command rapide runs Gherkin scenarios against a system treated as a black box.
package main

import (
	"os"

	"github.com/Carglass/rapide/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:], os.Stdout, os.Stderr))
}
