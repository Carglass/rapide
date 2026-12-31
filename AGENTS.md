# AGENTS.md

rapide is a malleable black-box verifier in Go: Gherkin scenarios, a YAML system description, project-local stdio capabilities, and uniform evidence of each run. Its main users are AI agents verifying their own work, so its kernel is self-legible (`rapide schema`, `rapide actions`), hard-line on verdicts, and precise about what failed and where. [docs/design.md](docs/design.md) holds the architecture and design decisions.

## Verify

Use [mise](mise.toml) for the pinned toolchain: Go, gopls and golangci-lint. In a fresh checkout run `mise trust && mise install`. Prefix the commands below with `mise exec --` if mise is inactive; do not use globally installed versions.

`make verify` checks formatting, runs `go vet`, the unit tests and the end-to-end tests. Run it before you call a change done.

The end-to-end tests in [e2e/](e2e/e2e_test.go) build rapide and run it against [fakesut](fakesut/main.go), a small service in this repository, with and without bug switches — plus tests for project capabilities, recording proxies, vacuity rejection, forbidden verdict keys, non-HTTP suites, and `rapide prove`. They compare rapide's terminal output with golden files in `e2e/testdata/`. When you change the output on purpose, run `make golden` and read the diff of the golden files: it is exactly what users and agents will see.

To try rapide by hand: `make fakesut`, or `make fakesut BUGS=wrong-total`.

## Layout

| Path | What it is |
| ---- | ---------- |
| `cmd/rapide` | the binary |
| `internal/cli` | commands (`run`, `check`, `prove`, `steps`, `actions`, `schema`), flags |
| `internal/config` | loading `rapide.yaml` (`participants`, `sut`, `proxies`, `capabilities`, `faults`, `steps`) and `steps/*.yaml`, positions for errors, built-in steps (`builtin.yaml`) |
| `internal/feature` | Gherkin files to scenarios, effective step clauses (`given`/`when`/`then`), `file:line` selection |
| `internal/steps` | Cucumber Expressions matching, undefined and ambiguous steps, snippets |
| `internal/expr` | `{{ }}` templates in CEL, matcher functions |
| `internal/match` | subset matching and mismatch paths |
| `internal/actions` | protocol-agnostic action registry and universal `expect`/`within`/`for`/`save` loop (`actions.go`); zero-privilege bundled HTTP observer (`http.go`) |
| `internal/capability` | language-neutral NDJSON JSON-RPC 2.0 stdio capability runtime, static manifest validation, hard-line observation-only enforcement |
| `internal/proxy` | thin kernel-owned recording HTTP proxy, redaction, `traceparent` capture, `proxy.calls` |
| `internal/sut` | managed participant process supervision, readiness probes (`http`, `tcp`, `command`, `none`), output capture, process-group teardown |
| `internal/runner` | end-to-end orchestration, vacuity gate, SHA-256 provenance, `rapide prove`, unified timelines and artifacts |
| `internal/report` | protocol-agnostic `report.json`, `junit.xml`, terminal output |
| `fakesut` | self-verification SUT with bug switches, project capability (`receipt`), managed mock participant (`webhook_sink`), and `.rapide/` suite |
| `e2e` | end-to-end tests and golden files |

## Rules

- **The world is clay; the judge is stone.** Capabilities act and observe, never return verdicts (`passed`/`ok`). Keep `internal/actions/actions.go` and `internal/report` free of protocol assumptions. First-party bundled capabilities must use the exact same observation contract as project capabilities.
- **Every capability is proven against fakesut.** A new kernel primitive or behaviour comes with a fakesut scenario and a bug switch (`FAKESUT_BUGS`) or e2e test that makes it fail, with a golden of the failure. A check that cannot fail proves nothing.
- **Use formats agents already know.** Gherkin, Cucumber Expressions, CEL, YAML, JSON-RPC 2.0, JUnit. Keep `rapide schema` and `rapide actions` accurate and self-contained.
- **Failures must be actionable without rerunning.** Say what was expected, what happened, where it is defined (file:line), any evidence/artifacts, and where the timeline is. Validate configuration and capability manifests before running anything, and report every problem at once.
- **Keep the output stable.** Terminal output and `report.json` are interfaces. Change them deliberately and update the goldens and the design doc together.
- **No new dependency without a reason.** rapide ships as one static binary and must start fast.
