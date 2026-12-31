# AGENTS.md

rapide is a malleable black-box verifier in Go: Gherkin scenarios, a YAML system description, project-local stdio capabilities, and uniform evidence of each run. It has two goals: let an agent **verify a change** by running and driving the system in a coding session, and **guard against regressions** with committed scenarios, in a session or in CI. Its main users are AI agents, so its kernel is self-legible (`rapide schema`, `rapide actions`), hard-line on verdicts, and precise about what failed and where. [docs/design.md](docs/design.md) holds the architecture and design decisions.

## Verify

`make verify` is the one command that proves a change. It runs every check with the versions pinned in [mise.toml](mise.toml); `make fix` applies the automatic fixes. Run `mise trust && mise install` once per checkout.

The end-to-end tests in [e2e/](e2e/e2e_test.go) run rapide against [fakesut](fakesut/main.go) and compare the terminal output with golden files. After changing the output on purpose, run `make golden` and read the diff: it is exactly what users and agents will see.

For code navigation use gopls, from an editor or the shell: `mise exec -- gopls references file.go:line:column`, and likewise `definition`, `implementation` and `rename -w`. `go doc ./internal/<package>` says what a package is for.

## When a check fails

Fix the cause. The checks are the rules of this repository, and [.golangci.yml](.golangci.yml) explains each one that is turned off.

- When a mistake can happen twice, make it impossible with a type. Failing that, add a lint rule whose message names the fix, or a test. Add a line here only when no check can catch it, and drop the line once one can.
- The ratchet in `.golangci.yml` lists old debt with its exact size. Lower or drop an entry when you improve the code; never raise or add one.

## Judgment

- **Know which goal you serve.** Verifying a change and guarding against regressions share the kernel but need different things. Name the goal in the issue or pull request, and do not make one pay for the other. See [Two goals, one kernel](docs/design.md#two-goals-one-kernel).
- **The world is clay; the judge is stone.** Capabilities act and observe, never return verdicts. First-party bundled capabilities use exactly the same observation contract as project capabilities.
- **Every kernel behaviour is proven against fakesut.** Give it a scenario and a bug switch, or an e2e test, that makes it fail, with a golden of the failure. A check that cannot fail proves nothing.
- **Use formats agents already know.** Gherkin, Cucumber Expressions, CEL, YAML, JSON-RPC 2.0, JUnit. Keep `rapide schema` and `rapide actions` accurate and self-contained.
- **Failures must be actionable without rerunning.** Say what was expected, what happened, where it is defined (file:line), any evidence, and where the timeline is. Validate everything before running anything, and report every problem at once.
- **Keep the output stable.** Terminal output and `report.json` are interfaces. Change them deliberately, together with the goldens and the design doc.
- **No new dependency without a reason.** rapide ships as one static binary and must start fast.
