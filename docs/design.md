# rapide: unimplemented design

This file tracks intended design that has not been implemented yet. Remove each item once it lands; when nothing remains, delete this file.

## Verify a change (Goal 1)

- **Richer promotion from live session to scenario:** Match recorded `rapide do` invocations against existing project step patterns (not only built-in HTTP steps), parameterize repeated values, and support appending into an existing `.feature` / `.rapide/steps/*.yaml` file without duplicating step definitions.
- **Data tables in `rapide step`:** Accept tabular input in `rapide step` so table-driven Gherkin steps can be run interactively in a live session.
- **Live config reload:** Reload modified `.rapide/rapide.yaml` (steps, capabilities, env) in-place on `rapide restart --all` instead of requiring `rapide up --replace`.
- **Session provenance & anti-tautology checks:** Record verifier provenance on live session artifacts and detect tautological expectations (e.g. `{{ any() }}`) during interactive verification, not only in `rapide prove`.

## Guard against regressions (Goal 2)

- **Base-branch provenance diffing:** Compare `.rapide/` provenance hashes against the base branch in CI so pull requests highlight when the verifier changed alongside the SUT.

## Shared kernel

- **Reusable capability packages:** Optional bundled convenience capabilities or shareable capability packages built strictly on the public NDJSON JSON-RPC 2.0 observation contract (never private kernel paths).
- **Cooperative virtual time protocol:** A kernel-owned virtual clock that participants and capabilities can opt into so time-dependent checks (expiry, retries, schedules) run fast and deterministically without wall-clock sleeps.
