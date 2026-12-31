# rapide: unimplemented design

This file tracks intended design that has not been implemented yet. Remove each item once it lands; when nothing remains, delete this file.

## Verify a change (Goal 1)

- **Real-world agent session study (Glanis):** Watch a coding agent verify a real change on Glanis with `rapide status` / `up` / `do` / `step` / `logs` / `restart` / `promote` / `down`, note any point where it bypasses rapide for `curl` or ad-hoc scripts, and close those gaps in the CLI or kernel.
- **Richer promotion from live session to scenario:** Match recorded `rapide do` invocations against existing project step patterns (not only built-in HTTP steps), parameterize repeated values, and support appending directly into an existing `.feature` file without duplicate step definitions.

## Guard against regressions (Goal 2)

- **Validate on Glanis end-to-end:** Exercise CI-equivalent checks, API scenarios, wallet/SDK actors, and database/backup capabilities against a real multi-service repository.
- **Packaging & CI ergonomics:** Release static binaries (goreleaser), provide a GitHub Action, and diff `.rapide/` provenance hashes against the base branch so pull requests highlight when the verifier changed alongside the SUT.

## Shared kernel

- **Reusable capability packages:** Optional bundled convenience capabilities or shareable capability packages built strictly on the public NDJSON JSON-RPC 2.0 observation contract (never private kernel paths).
- **Cooperative virtual time protocol:** A kernel-owned virtual clock that participants and capabilities can opt into so time-dependent checks (expiry, retries, schedules) run fast and deterministically without wall-clock sleeps.
