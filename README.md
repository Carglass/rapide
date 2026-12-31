<img src="assets/icon.svg" width="64" height="64" alt="">

# rapide

rapide is a **malleable black-box verifier** with **two goals on one stone kernel**:

1. **Verify a change** — during a coding session, an AI agent keeps the system running in a live session, drives one-off actions or steps, observes before asserting, inspects logs and proxies, restarts the SUT after editing code, and promotes worth-keeping checks into scenarios.
2. **Guard against regressions** — a committed list of Gherkin scenarios confirms, in a session or in CI, that the service still behaves as expected, with vacuity checks, verifier provenance, and fault-sensitivity proofs.

> **The world is clay. The judge is stone.** Projects and agents shape how rapide acts and observes in `.rapide/` (in any language, using the project's own SDKs). The `rapide` Go kernel owns process lifecycles, recording proxies, expectations, retries, quiet windows, vacuity checks, provenance, and uniform failure evidence. Capabilities return structured observations, never `passed` verdicts.

| | Verify a change | Guard against regressions |
|---|---|---|
| **Question** | Did my change do what I meant? | Does everything we promised still work? |
| **What to check** | Found by looking | Decided in advance, reviewed |
| **SUT lifetime** | Stays up across actions; restarts on code edits | Fresh for the run, always torn down |
| **Needs most** | Fast feedback, one-off actions, rich observations | Repeatability, stable checks, a clear exit code |
| **Main risk** | Convincing yourself without having checked | Checks go stale, flaky, or are weakened to pass |
| **What remains** | Evidence on `timeline.jsonl` (or a promoted scenario) | Committed `.feature` scenarios and step definitions |

**What a verdict means is the same in both.** Observing without `--expect` is legitimate while exploring and is always reported as `OBSERVED`. Only an evaluated expectation is `VERIFIED`. In a scenario, checking nothing fails as `vacuous`.

---

## Goal 1: Verify a change (live session)

Drop into a repository with `.rapide/rapide.yaml`, orient in one command, start a live session, and drive actions directly — no throwaway `.feature` files or `curl` scripts needed:

```sh
rapide status                                           # orient in one call: services, proxies, caps, scenarios
rapide up                                               # start participants, proxies, and capabilities

# Observe first (no --expect -> reported as OBSERVED, saves variable for follow-ups)
rapide do http.request method=POST path=/orders \
  bearer='{{ vars.token }}' \
  json='{"customer":"Ada","sku":"book","qty":2}' \
  --save 'order={{ response.body }}'

# Verify through the kernel (same expect/within/for loop -> VERIFIED or FAIL)
rapide do http.request path='/orders/{{ order.id }}' \
  bearer='{{ vars.token }}' \
  --expect '{"status":200,"body":{"status":"confirmed"}}' \
  --within 3s

# Call a project capability or recording proxy directly
rapide do receipt.inspect order_id='{{ order.id }}' token='{{ vars.token }}' \
  --expect '{"version":"v1","total":2400,"signature_valid":true}'
rapide do proxy.calls proxy=webhook method=POST path=/events --expect '{"count":1}' --within 3s

# Or reuse existing project step definitions in the same live session
rapide step 'Given I am signed in'
rapide step 'When "Ada" orders 1 "pen"'

# Edit code, restart just the SUT (services & proxies stay warm), inspect logs
rapide restart
rapide logs

# Promote verified checks into a regression scenario, then tear down cleanly
rapide promote --name "Ada places an order and verifies its receipt"
rapide down
```

Projects with zero participants (e.g. CLI, lint, or build capabilities) can run `rapide do <action> ...` directly without `rapide up`.

---

## Goal 2: Guard against regressions (committed scenarios)

```gherkin
Feature: Orders

  Scenario: An order is confirmed shortly after it is placed
    Given I am signed in
    When "Ada" orders 1 "pen"
    Then the order of "Ada" is eventually confirmed
```

A system description maps domain sentences to core actions, bundled HTTP/proxy observers, or project-local capabilities using standard formats: YAML, [Cucumber Expressions](https://github.com/cucumber/cucumber-expressions), and [CEL](https://cel.dev) inside `{{ }}`.

```yaml
# .rapide/rapide.yaml
version: 0

sut:
  command: [go, run, ./cmd/orders]
  inherit_env: [PATH, HOME]
  env:
    PORT: "{{ sut.port }}"
  ready:
    path: /health

capabilities:
  receipt:
    command: [go, run, ./.rapide/cap/receipt]

steps:
  - when: '{string} orders {int} {string}'
    params: [customer, qty, sku]
    do:
      - http.request:
          method: POST
          path: /orders
          bearer: "{{ token }}"
          json: { customer: "{{ customer }}", sku: "{{ sku }}", qty: "{{ qty }}" }
          save: { "orders[customer]": "{{ response.body }}" }

  - then: 'the signed receipt of {string} verifies for a total of {int}'
    params: [customer, total]
    do:
      - receipt.inspect:
          order_id: "{{ orders[customer].id }}"
          token: "{{ token }}"
          expect: { order_id: "{{ orders[customer].id }}", total: "{{ total }}", signature_valid: true }
```

When a check fails — in a live session or a committed scenario, in HTTP, a recording proxy, or a custom capability — the output gives everything needed to fix it without rerunning:

```text
FAIL  Malleable capabilities and recording proxies › A signed binary order receipt is decoded and verified
  scenario  .rapide/features/malleable.feature:6
  step      Then the signed receipt of "Ada" verifies for a total of 2400  (.rapide/features/malleable.feature:8)
  defined   .rapide/rapide.yaml:151  the signed receipt of {string} verifies for a total of {int}
  action    receipt.inspect  (.rapide/rapide.yaml:154)
  assertion observation did not match
            $.signature_valid: expected true, got false
  expected  5b238515223c9a0a
  receipt   RECEIPT|v1|ord-2|Ada-2qcqwrkt|2400|pending|0000000000000000
  artifacts .rapide/out/20261229-153000-a1b2/scenarios/04-malleable-capabilities-and-recording-proxies-a-signed-binary/artifacts/01-ord-2-receipt.bin
  sut log   (no output while this scenario ran)
  timeline  .rapide/out/20261229-153000-a1b2/scenarios/04-malleable-capabilities-and-recording-proxies-a-signed-binary/timeline.jsonl

11 passed, 1 failed (12 scenarios) in 1.2s
report    .rapide/out/20261229-153000-a1b2/report.json
rerun     rapide run --seed 1 .rapide/features/malleable.feature:6
```

## Install

```sh
go install github.com/Carglass/rapide/cmd/rapide@latest
```

## Commands

```sh
# Discover this project (shift left)
rapide status [--json]                          # instant overview: services, proxies, caps, scenarios, live session
rapide actions [--json]                         # list core, bundled, and project capability actions with schemas
rapide steps                                    # list the step vocabulary with file:line sources
rapide schema [--json]                          # self-contained config & capability protocol spec

# Verify a change (live session)
rapide up [--seed N] [--replace]                # start participants, proxies, and capabilities
rapide do <action> [k=v...] [--expect JSON]     # run one action (OBSERVED without --expect, VERIFIED with --expect)
rapide step '<sentence>' [--doc '...']          # run a defined Gherkin step in the live session
rapide logs [participant] [--tail N] [--all]    # inspect participant or capability logs
rapide restart [participant] [--all]            # restart the SUT (default) or named participant
rapide reset                                    # clear vars, proxy calls, history, and reset capabilities
rapide promote [--name '...'] [--out-feature p] # render verified session steps as a Gherkin scenario
rapide down                                     # stop the live session and tear down its process tree

# Guard against regressions (committed scenarios)
rapide check [paths...]                         # validate config, capability manifests, and resolve every step
rapide run [paths...] [--tags '...'] [--seed N] # run scenarios (.feature files, folders, or file:line)
rapide prove [paths...] [--fault name]          # prove observation sensitivity and declared faults
```

rapide looks for `.rapide/rapide.yaml` from the current directory upwards. Regression runs write `report.json` (with SHA-256 verifier provenance, assertion counts, surface coverage, and evidence gaps), `junit.xml`, logs, artifacts, and per-scenario `timeline.jsonl` under `.rapide/out/<run-id>/` (with `.rapide/out/latest`). Live sessions write their state and `timeline.jsonl` under `.rapide/out/` as well, completely isolated from `rapide run`.

Exit codes: `0` passed/ok, `1` verification failed or proof escaped, `2` configuration/usage/undefined step error, `3` participant/SUT failed to start or crashed, `130` interrupted.

## Key concepts

- **Managed `participants` & `sut`**: supervise zero, one, or many long-lived processes with `inherit_env`, `workdir: fresh`, port allocation, readiness probes (`path`, `tcp`, `command`, `none`), log capture, and guaranteed process-group teardown.
- **Recording `proxies`**: thin kernel-owned HTTP reverse proxies that sit in front of project mocks, redact credentials, record every call onto `timeline.jsonl`, and expose `proxy.calls` (with `trace: true` attribution).
- **Project `capabilities`**: executables in any language speaking NDJSON JSON-RPC 2.0 over stdin/stdout (`manifest`, `invoke`, `reset`, `shutdown`). Static manifests let `rapide check` validate parameters up front; the kernel rejects any verdict keys (`passed`, `ok`, etc.).
- **Universal modifiers**: every observing action and capability automatically gets kernel-owned `expect:` (CEL + JSON subset matchers), `within:` (retry-until-match), `for:` (quiet window), and `save:`.
- **Hard-line trust**: vacuous `Then` steps and assertion-less scenarios fail automatically; `rapide prove` perturbs recorded observations and runs declared `faults:` to confirm every check can fail.

See [fakesut/.rapide](fakesut/.rapide) for a complete working example.

## Developing rapide

See [AGENTS.md](AGENTS.md). In short: `mise install`, then `make verify`.

## License

[Apache License 2.0](LICENSE).
