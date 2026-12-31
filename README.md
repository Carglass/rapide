<img src="assets/icon.svg" width="64" height="64" alt="">

# rapide

rapide is a **malleable black-box verifier**. Projects and AI agents shape how it acts and observes — in any language, using the project's own SDKs and tools — while the `rapide` Go kernel owns process lifecycles, expectations, retries, quiet windows, vacuity checks, provenance, and uniform failure evidence.

> **The world is clay. The judge is stone.** Capabilities return structured observations, never `passed` verdicts.

It has two goals, built on the same kernel:

- **Verify a change**: an agent runs and drives the system during a coding session to check that what it just did works.
- **Guard against regressions**: a committed list of scenarios confirms, in a session or in CI, that the service still behaves as expected.

Today rapide covers the second goal. The first is next: a live session an agent can act on without writing a scenario does not exist yet. [Two goals, one kernel](docs/design.md#two-goals-one-kernel) explains the difference and where each stands.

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

When a scenario fails — whether in HTTP, a recording proxy, or a custom capability — the output gives everything needed to fix it without rerunning:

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

## Use

```sh
rapide schema                                   # self-contained config & capability protocol spec (--json)
rapide actions                                  # list core, bundled, and project capability actions (--json)
rapide check                                    # validate config, capability manifests, and resolve every step
rapide run                                      # run all scenarios under .rapide/features
rapide run .rapide/features/orders.feature:10   # run the scenario on that line
rapide run --tags "@smoke and not @wip"
rapide prove                                    # prove observation sensitivity and declared faults
rapide steps                                    # list the step vocabulary with file:line sources
```

rapide looks for `.rapide/rapide.yaml` from the current directory upwards. Each run writes `report.json` (with SHA-256 verifier provenance, assertion counts, surface coverage, and evidence gaps), `junit.xml`, participant/capability logs, raw artifacts, and per-scenario `timeline.jsonl` under `.rapide/out/<run-id>/`, with `.rapide/out/latest` pointing to the last run.

Exit codes: `0` passed, `1` scenario failed or proof escaped, `2` configuration/manifest error or undefined step, `3` participant/SUT failed to start, `130` interrupted.

## Key concepts

- **Managed `participants` & `sut`**: supervise zero, one, or many long-lived processes with `inherit_env`, `workdir: fresh`, port allocation, readiness probes (`path`, `tcp`, `command`, `none`), log capture, and guaranteed process-group teardown. Zero participants works cleanly for CLI, lint, build, or test suites.
- **Recording `proxies`**: thin kernel-owned HTTP reverse proxies that sit in front of project mocks, redact credentials, record every call onto `timeline.jsonl`, and expose `proxy.calls` (with `trace: true` scenario attribution).
- **Project `capabilities`**: executables in any language speaking NDJSON JSON-RPC 2.0 over stdin/stdout (`manifest`, `invoke`, `reset`, `shutdown`). Static manifests let `rapide check` validate parameters up front; the kernel rejects any verdict keys (`passed`, `ok`, etc.).
- **Universal modifiers**: every observing action and capability automatically gets kernel-owned `expect:` (CEL + JSON subset matchers), `within:` (retry-until-match), `for:` (quiet window), and `save:`.
- **Hard-line trust**: vacuous `Then` steps and assertion-less scenarios fail automatically; `rapide prove` perturbs recorded observations and runs declared `faults:` to confirm every check can fail.

See [docs/design.md](docs/design.md) for the full architecture and [fakesut/.rapide](fakesut/.rapide) for a complete working example.

## Developing rapide

See [AGENTS.md](AGENTS.md). In short: `mise install`, then `make verify`.

## License

[Apache License 2.0](LICENSE).
