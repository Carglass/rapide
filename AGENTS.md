# AGENTS.md

## Goals

rapide is a malleable black-box verifier in Go built for two goals on one kernel:

1. **Verify a change.** Let a coding agent run the system in a live session, drive one-off actions or steps, observe before asserting, inspect logs/proxies/timelines, and promote worth-keeping checks into scenarios. Shift left: an agent dropped into a repo must immediately see what it can run and get fast, reliable answers without bypassing rapide.
2. **Guard against regressions.** Run committed Gherkin scenarios locally or in CI with repeatable isolation, vacuity enforcement, provenance hashing, and fault-sensitivity proofs.

Never make one goal pay for the other; when they pull apart, separate entry points, never the kernel.

## Non-goals

- **No verdicts from clay.** Capabilities act and observe; they never return pass/fail verdicts. Bundled actions use the exact same observation contract as project capabilities.
- **No silent weakening of green.** Observing without an expectation is reported as `OBSERVED`, never `VERIFIED`; in scenarios, checking nothing fails as vacuous.
- **No closed protocol-by-protocol DSL.** Extend via standard formats (Gherkin, Cucumber Expressions, CEL, YAML, JSON-RPC 2.0, JUnit) and project capabilities.
- **No unforced dependencies or slow startup.** rapide ships as one fast static Go binary.

## Quality (potato pyramid)

Enforce rules at the strongest layer possible, from bottom to top:

1. **Types** — make invalid states unrepresentable.
2. **Static checks** — encode rules as linters or import guards in [.golangci.yml](.golangci.yml) with messages that name the fix. Lower or drop ratchet entries when improving debt; never raise or add one.
3. **Tests** — prove every kernel behaviour against [fakesut](fakesut/main.go) with a failure case (bug switch or e2e test) and golden output (`make golden`).
4. **Prose** — add a line here only when no check above can catch it, and delete the line once one can.

Run `make verify` (`make fix` for autofixes). Fix causes, never suppress checks.

## Merging

CI (`verify`) is required on `main` and cannot be bypassed. The 1-review ruleset is for external contributors; agents acting with maintainer/admin permissions on `Carglass/rapide` may squash-merge PRs directly once `verify` passes (using `--admin` to bypass `REVIEW_REQUIRED` without asking).
