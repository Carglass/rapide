<img src="assets/icon.svg" width="64" height="64" alt="">

# rapide

rapide tests a backend service from the outside. It starts the service, drives it through scenarios written in Gherkin, observes what it does, and writes evidence of each run. It is built so that AI agents can check their own changes end to end, and so that people can read and discuss the scenarios.

```gherkin
Feature: Orders

  Scenario: An order is confirmed shortly after it is placed
    Given I am signed in
    When "Ada" orders 1 "pen"
    Then the order of "Ada" is eventually confirmed
```

A system description maps each sentence to actions. There is no code to write, and every syntax is a standard one: YAML, [Cucumber Expressions](https://github.com/cucumber/cucumber-expressions) for the sentences, and [CEL](https://cel.dev) inside `{{ }}`.

```yaml
# .rapide/rapide.yaml
version: 0

sut:
  command: [go, run, ./cmd/orders]
  env:
    PORT: "{{ sut.port }}"
  ready:
    path: /health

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

  - then: 'the order of {string} is eventually confirmed'
    params: [customer]
    do:
      - http.request:
          path: "/orders/{{ orders[customer].id }}"
          bearer: "{{ token }}"
          expect: { status: 200, body: { status: confirmed } }
          within: 3s
```

When a scenario fails, the output says what to fix:

```text
FAIL  Orders › An order is confirmed shortly after it is placed
  scenario  .rapide/features/orders.feature:10
  step      Then the order of "Ada" is eventually confirmed  (.rapide/features/orders.feature:12)
  defined   .rapide/rapide.yaml:50  the order of {string} is eventually confirmed
  action    http.request  (.rapide/rapide.yaml:53)
  assertion response did not match, still after 3s (11 attempts)
            $.body.status: expected "confirmed", got "pending"
  request   GET http://127.0.0.1:35537/orders/ord-3
  response  200 in 0ms  {"id":"ord-3","customer":"Ada","sku":"pen","qty":1,"total":150,"status":"pending"}
  sut log   (no output while this scenario ran)
  timeline  .rapide/out/20261219-155538-e190/scenarios/05-orders-an-order-is-confirmed/timeline.jsonl

8 passed, 1 failed (9 scenarios) in 3.1s
report    .rapide/out/20261219-155538-e190/report.json
rerun     rapide run --seed 1 .rapide/features/orders.feature:10
```

## Status

An early prototype. It drives services over HTTP, started as a local command. Postgres, HTTP mocks, Kafka, container-based services and a GitHub Action come next: see the [design](docs/design.md) and its milestones.

## Install

```sh
go install github.com/Carglass/rapide/cmd/rapide@latest
```

## Use

```sh
rapide run                                  # every scenario under .rapide/features
rapide run .rapide/features/orders.feature:10   # the scenario on that line
rapide run --tags "@smoke and not @wip"
rapide check                                # resolve every step without running anything
rapide steps                                # list the sentences you can use
```

rapide looks for `.rapide/rapide.yaml` from the current folder upwards. Each run writes `report.json`, `junit.xml`, the service's output and a timeline per scenario to `.rapide/out/<run-id>/`, with `.rapide/out/latest` pointing to the last one.

Exit codes: `0` passed, `1` a scenario failed, `2` configuration error or undefined step, `3` the service did not start, `130` interrupted.

## Writing a system description

- **`sut`**: how to start the service. `command` runs from the project root, or from an empty temporary folder with `workdir: fresh`. `env` is added to rapide's environment. `inherit_env` (for example `[PATH, HOME, "LC_*"]`) limits what the service inherits from that environment, so leftover settings in a shell cannot change a run. rapide waits until `ready.path` answers `ready.status` (default 200) within `ready.timeout` (default 30s).
- **`vars`**: values every expression can read as `vars`.
- **`types`**: custom parameter types for the sentences, as regular expressions, e.g. `role: nurse|physician`.
- **`steps`**: each has a pattern under `given`, `when`, `then` or `step` (matching ignores the keyword, as in Cucumber), `params` naming its placeholders in order, and the actions to run under `do`. Steps can also live in `.rapide/steps/*.yaml`.

Actions: `http.request`, `expect.response`, `expect.value` and `set` (`rapide actions` lists them). Expressions see the step's parameters, saved values, `response`, `vars`, `sut`, `uid` (unique per scenario), `now`, `env`, `docstring` and `table`. Expected values are matched as subsets and can use matchers: `any()`, `absent()`, `uuid()`, `regex('...')`, `gt`/`gte`/`lt`/`lte(n)`, `len(n)`, and `check(<predicate on _>)`.

The [design](docs/design.md) has the details, and [fakesut/.rapide](fakesut/.rapide) is a complete example.

## Developing rapide

See [AGENTS.md](AGENTS.md). In short: `make verify`.

## License

[Apache License 2.0](LICENSE).
