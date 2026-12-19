# AGENTS.md

rapide is a Go CLI that tests a backend service from the outside: Gherkin scenarios, a YAML system description, evidence of each run. Its main users are AI agents checking their own work, so its output must say precisely what failed and where. [docs/design.md](docs/design.md) holds the design, the decisions behind it and the milestones.

## Verify

`make verify` checks formatting, runs `go vet`, the unit tests and the end-to-end tests. Run it before you call a change done. It takes a few seconds.

The end-to-end tests in [e2e/](e2e/e2e_test.go) build rapide and run it against [fakesut](fakesut/main.go), a small service in this repository, with and without bug switches. They compare rapide's terminal output with golden files in `e2e/testdata/`. When you change the output on purpose, run `make golden` and read the diff of the golden files: it is exactly what users and agents will see.

To try rapide by hand: `make fakesut`, or `make fakesut BUGS=wrong-total`.

## Layout

| Path | What it is |
| ---- | ---------- |
| `cmd/rapide` | the binary |
| `internal/cli` | commands and flags |
| `internal/config` | loading `rapide.yaml` and `steps/*.yaml`, positions for errors, the built-in steps (`builtin.yaml`) |
| `internal/feature` | Gherkin files to scenarios, `file:line` selection |
| `internal/steps` | Cucumber Expressions matching, undefined and ambiguous steps, snippets |
| `internal/expr` | `{{ }}` templates in CEL, matcher functions |
| `internal/match` | subset matching and mismatch paths |
| `internal/actions` | built-in actions: `http.request`, `expect.response`, `expect.value`, `set` |
| `internal/sut` | starting the service, readiness, output capture, stopping its process group |
| `internal/runner` | a run end to end: resolve, start, run scenarios, write evidence |
| `internal/report` | `report.json`, `junit.xml`, terminal output |
| `fakesut` | the service rapide verifies itself against, with its `.rapide/` scenarios |
| `e2e` | end-to-end tests and golden files |

## Rules

- **Every capability is proven against fakesut.** A new action or behaviour comes with a fakesut scenario that uses it and a bug switch (`FAKESUT_BUGS`) that makes that scenario fail, with a golden of the failure. A check that cannot fail proves nothing.
- **Use formats agents already know.** Gherkin, Cucumber Expressions, CEL, YAML, JUnit. Extend them through their own mechanisms (custom parameter types, CEL functions) instead of inventing syntax.
- **Failures must be actionable without rerunning.** Say what was expected, what happened, where it is defined (file:line), and where the evidence is. Validate the configuration before running anything, and report every problem at once.
- **Keep the output stable.** Terminal output and `report.json` are interfaces. Change them deliberately and update the goldens and the design doc together.
- **No new dependency without a reason.** rapide ships as one static binary and must start fast.
