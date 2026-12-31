# rapide: architecture & design

Status: **Milestone 2.5 (malleable core)** is built and verified against `fakesut`.

## Vision: Malleable World, Unbendable Verdict

rapide is a black-box verifier. It lets AI agents verify their own work, and guards services against regressions with scenarios humans can review in pull requests. These are [two distinct goals](#two-goals-one-kernel) on one kernel.

Every non-trivial project quickly hits domain-specific verification needs that no fixed built-in catalog can anticipate — SDK-heavy clients (e.g. a patient wallet), stateful mocks (e.g. OIDC), custom binary encodings, build/conformance/bundle checks, or bespoke buses. Rather than growing a closed, protocol-by-protocol DSL, rapide adopts the **malleable software** model with a **hard line on verifier integrity**:

- **The world is clay (`.rapide/`).** Projects and their agents shape how rapide acts and observes — in any language, using the project's own SDKs and toolchains — committed directly into the repository.
- **The judge is stone (the Go kernel).** rapide's single static binary owns process lifecycles, isolation, expectations, retries, quiet windows, vacuity checks, uniform evidence, provenance hashing, and fault-sensitivity proofs.
- **Hard-line contract:** capabilities return **observations**, never `passed` verdicts. An agent can reshape how rapide drives and observes a system, but cannot silently weaken what green means.

Four design principles follow:

- **Self-legible.** `rapide schema` and `rapide actions` expose the full configuration grammar, action parameters, and capability wire protocol directly from the binary, so an agent dropped into a repository can mold rapide without external docs.
- **Fast and hermetic.** Single static Go binary, explicit `inherit_env` allowlists, fresh working directories, deterministic `--seed` IDs, and guaranteed process-group teardown on exit, crash, or Ctrl-C.
- **Precise, uniform failures.** Whether an assertion fails on HTTP, a recording proxy, or a 30-line TypeScript capability, the terminal output gives the exact `file:line`, `$.path` mismatch, structured evidence, attached artifacts, logs, timeline path, and a reproducible `rerun` command.
- **Demonstrated sensitivity.** A check that cannot fail proves nothing. Vacuity detection rejects assertion-less `Then` steps and scenarios; `rapide prove` perturbs recorded observations and runs declared `faults:` to prove every check actually catches regressions.

## Two goals, one kernel

rapide serves two goals that look alike and pull in different directions. Every feature must say which one it serves.

- **Verify a change.** An agent in a coding session runs the SUT, drives it and looks at what it does, to find out whether the change it just made works. It has to be quick and reliable, and it must not assume in advance how the SUT works.
- **Guard against regressions.** A committed list of scenarios confirms that the SUT still behaves as expected at service level. It runs in a coding session or in CI.

| | Verify a change | Guard against regressions |
|---|---|---|
| **Question** | Did my change do what I meant? | Does everything we promised still work? |
| **What to check** | Found by looking | Decided in advance, reviewed |
| **SUT lifetime** | Stays up across many actions, restarts when the code changes | Fresh for the run, always torn down |
| **Needs most** | Short feedback loop, free-form actions, rich observations | Repeatability, stable checks, a clear exit code |
| **Main risk** | The agent convinces itself without having checked | Checks go stale, flaky, or are weakened to pass |
| **What remains** | Evidence of what was observed | Scenarios and step definitions in the repository |

Both use the same stone kernel: participant supervision, proxies, capabilities, the `expect`/`within`/`for`/`save` loop, timelines and precise failures. Neither gets a private path around it.

**Where they meet.** A verification worth keeping becomes a scenario. The agent explores freely, then promotes what matters into the regression suite.

**What a verdict means is the same in both.** Observing without checking is legitimate while exploring, and is reported as an observation. Only an evaluated expectation can be called verified. In a scenario, checking nothing stays a failure.

### Where each goal stands

**Guarding against regressions is built.** `rapide run`, `check` and `prove`, Gherkin, the step vocabulary, the vacuity gate, provenance and JUnit output serve it.

**Verifying a change is only partly served.** An agent can write a throwaway `.feature` file and run it, using the built-in HTTP steps or its own. Three things are missing:

1. **A live session.** Every run starts and stops the whole system. Nothing keeps it up between actions.
2. **One-off actions.** Sending one request or invoking one capability takes a scenario, and a step definition for anything the built-in steps do not cover.
3. **Observing before asserting.** `rapide run` rejects a scenario with no expectation, so there is no way to simply look.

An agent that meets these gaps falls back on `curl` and its own scripts, and loses the evidence, the proxies and the kernel's verdicts.

### Deciding where a feature belongs

- Name the goal in the issue or the pull request. If it serves both, say how for each.
- Do not make one goal pay for the other: exploring must not require writing Gherkin, and a suite must not depend on what a session left behind.
- When the two conflict, separate the entry points, never the kernel.

## Architecture: Stone Kernel vs. Clay

| Layer | Where | What it owns |
|---|---|---|
| **Declarative clay** | `.rapide/rapide.yaml`, `steps/*.yaml`, `features/*.feature` | Gherkin scenarios, Cucumber Expressions step vocabulary, CEL templates, custom parameter types, declared faults |
| **Programmable clay** | `.rapide/` executables (any language) | Project-local **capabilities** speaking NDJSON JSON-RPC 2.0 over stdio (actors, stateful mocks, decoders, build/CI/CLI observers, DB/bus adapters) |
| **Stone kernel** | `rapide` Go binary | Managed participant supervision, thin HTTP recording proxies, upfront manifest & config validation (`rapide check`), universal `expect`/`within`/`for`/`save` engine, CEL + `internal/match`, vacuity gate, unified `timeline.jsonl` + artifacts + evidence gaps + surface coverage, SHA-256 provenance, `rapide prove` |

### Core protocol-agnostic kernel

`internal/actions` and `internal/report` contain zero protocol assumptions:

- Every observing action (bundled or project capability) implements the same `Observe(ctx, sc, params) (*Result, error)` contract and returns an observation envelope (`observation`, `events`, `artifacts`, `evidence`, `gaps`, `coverage`).
- The kernel runs the universal execution loop for every observing action:
  - **`expect:`** evaluates CEL + JSON subset/matcher comparison via `internal/match`.
  - **`within:`** retries with exponential backoff until `expect:` matches or the deadline expires (with a final attempt at the deadline).
  - **`for:`** holds a quiet window — once matched, keeps re-observing to ensure the expectation stays true for the entire duration (replacing flaky `sleep` calls).
  - **`save:`** assigns scenario variables with `{{ observation }}` in scope.
- Bundled `http.request` and `expect.response` sit on top of this exact contract with no privileged hooks on `actions.Scenario` or `report.StepError`.

## Layout in a repository

```text
.rapide/
  rapide.yaml             # participants, proxies, capabilities, faults, vars, types, steps
  steps/*.yaml            # optional: step vocabulary split by domain
  features/*.feature      # plain Gherkin scenarios
  capabilities/           # optional: project-local stdio JSON-RPC executables
  out/                    # run output (gitignored automatically)
    latest -> <run-id>
    <run-id>/
      report.json         # source of truth: summary, provenance, coverage, gaps, scenarios
      junit.xml
      <participant>.log   # captured output of each managed participant (e.g. sut.log)
      cap-<name>.log      # captured stderr of each capability
      scenarios/<nn>-<slug>/
        timeline.jsonl    # unified time-ordered events across steps, actions, participants, proxies
        artifacts/        # raw binary/text artifacts attached by capabilities
```

## Managed participants & recording proxies

A suite may declare **zero, one, or many** managed long-lived processes under `participants:` (with `sut:` as shorthand for a participant named `sut` with `role: sut`). Zero participants is valid for CLI, build, lint, typecheck, test, or conformance suites.

Startup order is deterministic and teardown runs in reverse order (whole process groups, plus `workdir: fresh` cleanup):

1. **Service participants** (`role: service`) — e.g. stateful OIDC mocks, webhook sinks, local databases.
2. **Recording proxies** (`proxies:`) — thin kernel-owned HTTP reverse proxies that forward to a target (such as `{{ participants.webhook_sink.url }}`), redact credentials, capture `traceparent`, stream `proxy_http` events onto `timeline.jsonl`, and expose `proxy.calls` for `expect:` / `within:` / `for:` assertions (with optional `trace: true` scenario attribution).
3. **SUT participants** (`role: sut`) — can reference both `{{ participants.<name>.url }}` and `{{ proxies.<name>.url }}` in their `env:`. If a `sut` participant exits unexpectedly, remaining scenarios are skipped.

Readiness probes support `path` (HTTP), `tcp` (`true` or `host:port`), `command` (polled until exit 0), or `none: true`.

## Stdio JSON-RPC capability protocol (`protocol_version: 1`)

Capabilities are declared under `capabilities:` in `rapide.yaml` and speak newline-delimited JSON-RPC 2.0 on stdin/stdout (writing logs to stderr):

1. **`manifest`** — queried during `rapide check`, `rapide actions`, and `rapide run`. Returns `protocol_version: 1`, `name`, `description`, `lifecycle` (`"oneshot"`, `"scenario"`, or `"run"`), and `actions` with typed parameter schemas and return shapes. Action names must start with `<capability_name>.`.
2. **`invoke`** — receives `{ action, params, context }` (where `context` carries `run_id`, `seed`, `uid`, `trace_id`, `traceparent`, `scenario`, `project_root`, `run_dir`, `scenario_dir`, `sut`, `participants`, `proxies`).
   - **Hard-line envelope enforcement:** the result object may contain ONLY `observation`, `events`, `artifacts`, `evidence`, `gaps`, and `coverage`. Returning verdict keys (`passed`, `pass`, `ok`, `failed`, `verdict`, `success`) or any unknown top-level key fails immediately with a protocol error.
3. **`reset`** — sent before each scenario to `lifecycle: "run"` capabilities (`-32601` method not found is ignored).
4. **`shutdown`** — best-effort graceful shutdown before closing stdin and signalling the process group.

Because manifests are static, `rapide check` validates every capability action name, required parameter, unknown parameter, and modifier duration (`within:`, `for:`) before anything executes.

## Trust primitives: Vacuity, Provenance, and `rapide prove`

Because AI agents can edit `.rapide/` alongside the system under test, the kernel enforces three trust layers:

1. **Vacuity gate.** Every `Then` step (including `And`/`But` continuing a `Then` clause) and every scenario must evaluate at least one expectation. Otherwise it fails with `kind: "vacuous"`. `report.json` records assertion counts at step, scenario, and summary levels.
2. **Verifier provenance.** `report.json` records SHA-256 digests of `rapide.yaml`, `steps/*.yaml`, executed `.feature` files, capability manifest JSONs, and local capability scripts, rolled into a single `provenance.verifier_hash`. CI and reviewers can immediately see when the verifier changed alongside the SUT.
3. **`rapide prove`.** Runs the baseline suite, then:
   - **Observation perturbation:** mutates every recorded observation (scalar perturbations, wrong types, key deletion, list resizing, inserting keys for `absent()`) and confirms every expectation rejects perturbation. Tautologies (`matches: "{{ any() }}"`, `check(true)`, empty `{}`) are reported as `ESCAPED` with `file:line` and exit code 1. Compound expressions whose output never changed across sampled perturbations are reported as `UNPROVEN` (not counted as sensitive, without failing the exit code).
   - **Declared faults (`faults:`):** injects each declared fault's environment overrides and confirms the suite catches it (and fails any listed `expect_fail` scenarios).

## CLI

```text
rapide run [flags] [paths...]    # run scenarios (.feature files, folders, or file:line)
rapide check [flags] [paths...]  # validate config, capability manifests, and resolve every step
rapide prove [flags] [paths...]  # prove observation sensitivity and declared faults
rapide steps [flags]             # list step definitions with file:line sources
rapide actions [flags]           # list core, bundled, and capability actions with schemas (--json)
rapide schema [--json]           # print the self-contained authoring & capability protocol spec
rapide version                   # print version
```

Exit codes: `0` passed, `1` scenario failed or proof escaped, `2` configuration/manifest/undefined step error, `3` participant/SUT failed to start, `130` interrupted.

## Self-verification (`fakesut`)

rapide proves every kernel primitive against `fakesut` (`make verify`):

- `fakesut/main.go` serves an HTTP orders API, a custom signed binary receipt endpoint (`GET /orders/{id}/receipt`), and an async confirmation webhook, controlled by `FAKESUT_BUGS` (`wrong-status`, `wrong-total`, `never-confirm`, `cancel-twice`, `skip-auth`, `bad-receipt`, `skip-webhook`, `crash`).
- `fakesut/.rapide/cap/receipt` is a project-local `lifecycle: "run"` stdio capability that decodes the binary receipt, attaches raw bytes as an artifact, emits events and coverage, and catches `bad-receipt`.
- `fakesut/.rapide/mock/webhook` is a managed `service` participant behind `proxies.webhook`, catching `skip-webhook` with `within:` + `trace: true` and verifying quiet-window silence with `for: 400ms`.
- `e2e/` verifies passing runs, every bug switch against golden files, vacuity rejection, forbidden verdict rejection, non-HTTP capability-only suites, `rapide schema`/`rapide actions`, and `rapide prove`.

## Milestones

- **M1–M2 (done):** Go CLI skeleton, Gherkin, Cucumber Expressions, CEL, subset matchers, HTTP, SUT process supervision, evidence & goldens.
- **M2.5 (done — current):** Malleable core pivot. Protocol-agnostic `actions` and `report` kernel; universal `expect`/`within`/`for`/`save`; generalized `participants`; kernel recording `proxies`; NDJSON JSON-RPC 2.0 `capabilities` with hard-line observation-only enforcement; vacuity gate; SHA-256 provenance; `rapide prove`; self-legible `rapide schema` and `rapide actions`.
- **Next, to verify a change (first priority):**
  - Watch an agent work on a real Glanis change, and note where it bypasses rapide.
  - Design and build live sessions, one-off actions and observation without assertion from what that shows. Command names and shape are still open.
  - Promote a verification into a scenario.
- **Next, to guard against regressions (driven by real repositories like Glanis):**
  - Validate the malleable core end-to-end on Glanis (CI-equivalent global checks, API scenarios, wallet/SDK actors, database/backup checks).
  - Optional reusable capability packages / bundled convenience capabilities built strictly on the same public stdio/observation contract (never private kernel paths).
  - Cooperative virtual time protocol (kernel owns virtual clock; projects/SUTs opt in safely).
  - Packaging & CI ergonomics (goreleaser, GitHub Action, base-branch `.rapide/` provenance diffing).
