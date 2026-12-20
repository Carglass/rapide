# rapide: prototype design

Status: milestones 1 and 2 are built (see [Prototype milestones](#prototype-milestones)). Sections about later milestones describe the intended design and may change.

## Purpose

rapide tests a backend service end to end as a black box. It builds the world around the service (Given), triggers it (When), observes the side effects (Then) and saves the evidence.

Its main users are AI agents that need to verify their own changes. Humans come second: they review the scenarios in pull requests and discuss them across teams. Three requirements follow:

- **Fast and hermetic.** A run starts from nothing, needs no shared environment and fits a CI job.
- **Precise failures.** A failing step says what was expected, what happened, and where the evidence is, in a form an agent can act on without rerunning anything.
- **Self-verifying.** rapide proves its own behaviour against a fake service in this repository, so an agent working on rapide can check its work with one command.
- **Familiar formats.** Wherever rapide needs a syntax, it uses one agents already know well: Gherkin, Cucumber Expressions, CEL, YAML, JUnit. It invents no syntax of its own, so agents write correct suites on the first try.

## Decisions

| Area | Decision |
|---|---|
| Implementation | Go, released as one static binary. Open source, released with goreleaser and a GitHub Action. |
| Platforms | Linux CI runners and Linux or macOS developer machines. Docker (Engine, Desktop, OrbStack, Colima) and Podman must all work. |
| SUT launch | A local command, one or more Docker images, or a docker-compose file. |
| System description | Declarative YAML that maps domain sentences to built-in actions. A small set of generic built-in steps is also available for quick starts and debugging. |
| Step patterns | [Cucumber Expressions](https://github.com/cucumber/cucumber-expressions), with custom parameter types. |
| Expressions | [CEL](https://cel.dev) (`cel-go`) inside `{{ }}`. One language for templating, extracting values from responses and matching. |
| World | rapide runs HTTP dependencies as mocks it records. Postgres and Kafka run as real containers that rapide seeds and inspects. |
| Containers | [testcontainers-go](https://golang.testcontainers.org), with its Postgres, Redpanda and compose modules. |
| Routing to mocks | In Docker mode, mocks answer under the real hostnames through network aliases. In local mode, rapide injects env vars such as `PAYMENTS_URL=http://127.0.0.1:<port>`. |
| v1 protocols | HTTP/REST and webhooks in both directions, Kafka, Postgres. gRPC and MySQL come later. |
| Unmatched outbound calls | Strict: rapide answers 501 and fails the scenario. A dependency can be marked lenient or given a default response. |
| Fault injection | Not in v1. |
| Parallelism | One shared SUT per run. Outbound traffic is attributed to scenarios through the `traceparent` the SUT propagates. Scenarios run serially until the system description declares that propagation. |
| DB checks | Scoped by default to the keys a scenario captured. `@serial` scenarios run alone at the end and get full-table before/after diffs. |
| Evidence | `report.json` is the source of truth, with terminal output written for agents. JUnit XML and a GitHub job summary are generated from it. |
| Time control | Not in the MVP: use short durations configured through env. It remains an important problem; see [Time](#time-later). |
| Client actors | Not in the MVP. These are SDK-heavy clients such as glanis's patient wallet. |

## Concepts

- **SUT** (system under test): the process, container or compose project rapide starts and treats as a black box.
- **World**: everything the SUT talks to. Mocks are run by rapide; infrastructure is real containers that rapide owns.
- **System description**: `.rapide/rapide.yaml` in the SUT's repository. It says how to start the SUT and its world, and it defines the step vocabulary.
- **Feature files**: `.rapide/features/*.feature`, plain Gherkin.
- **Action**: a built-in operation that a step runs, such as `http.request`, `expect.sql` or `mock.stub`.
- **Run**: a single invocation of rapide, which writes to `.rapide/out/<run-id>/`.

## Layout in a SUT repository

```text
.rapide/
  rapide.yaml          # SUT, world, step vocabulary
  steps/*.yaml         # optional: vocabulary split by domain
  features/*.feature   # scenarios
  fixtures/            # SQL seeds, JSON bodies, schemas
  out/                 # run output (gitignored)
```

## Run lifecycle

1. **Load.** Parse `rapide.yaml` and the feature files. Compile the step patterns. Fail fast on any step with no definition, or with more than one, and print the closest matches.
2. **Boot the world.** Start the infrastructure containers in parallel and the mock servers in-process. Wait until each is ready.
3. **Start the SUT.** Use a fresh working directory, inject env (ports, URLs, connection strings), capture stdout and stderr, then wait for the readiness probe. The SUT inherits rapide's environment unless `inherit_env` lists the variables it may take (`[PATH, HOME, "LC_*"]`). A service that reads its configuration from the environment should list them, so a `DATABASE_URL` or TLS setting left in a shell never reaches the run. Templates can still pass any other variable explicitly with `{{ env.NAME }}`.
4. **Run scenarios.** Before each one, reset the mocks and allocate scenario variables such as `uid`. Steps run in order and each one records a timeline entry. Unmatched outbound calls fail the scenario.
5. **Run `@serial` scenarios** one at a time, with full-table diffs.
6. **Write the report** (`report.json`, `junit.xml`, `summary.md`, timelines, SUT log), then tear everything down, including after a crash or Ctrl-C.

### Shared state

The SUT starts once per run, so scenarios share its state. Many services seed data at startup (glanis seeds organisations and staff) and keep their DB connections open, which makes dropping or restoring the database between scenarios impractical. The MVP therefore resets nothing in the DB. Scenarios create their own data with unique values (`{{ uid }}`), and checks are scoped to that data. A later `reset: truncate` with a `keep:` list of tables can serve services that tolerate it.

### Waiting for effects

There is no `sleep` action. Checks that observe something asynchronous retry until they pass or a deadline runs out:

- `http.request` with `expect:` and `within: 3s` repeats the request until the response matches. It tries again right at the deadline before failing.
- `expect.response` and `expect.value` check a response or value that is already there, so they never wait.
- Later checks of the world (`expect.call`, `expect.sql`, `expect.kafka`) will retry by default (5s, set with `within:`). A negative check such as `expect.no_call` will pass only after a quiet window (default 500ms) with no matching call.

## System description

The sketch below targets glanis's provider node. The `sut` part is what rapide reads today. `world`, `expect.sql` and `propagates` arrive with the Postgres and Kafka milestones, so their shape may still change.

```yaml
version: 0

sut:
  command: [node_modules/.bin/tsx, "{{ project.root }}/services/core/src/main.ts"]
  workdir: fresh                        # empty temp cwd: glanis writes .data/dev-org-keys there
  inherit_env: [PATH, HOME]             # nothing else from the caller's shell reaches the SUT
  env:
    GLANIS_DEV: "1"
    PORT: "{{ sut.port }}"
    DATABASE_URL: "{{ world.db.url }}"
    GLANIS_EXPIRY_SWEEP_MS: "200"       # short durations until time control exists
  ready:
    path: /v1/health                    # polled until it answers status (default 200)
    timeout: 60s
  propagates: []                        # add [traceparent] to enable parallel scenarios

world:
  db:
    kind: postgres
    image: postgres:19

vars:
  tokens: { receptionist: dev-desk, nurse: dev-moreau, physician: dev-brandt }

types:                                  # Cucumber Expressions custom parameter types
  role: receptionist|nurse|physician
  date: \d{4}-\d{2}-\d{2}

steps:
  - when: 'the receptionist registers {string} born {date}'
    params: [name, birthDate]           # names the placeholders, in order
    do:
      - http.request:
          method: POST
          path: /v1/patients
          bearer: "{{ vars.tokens.receptionist }}"
          json: { displayName: "{{ name + ' ' + uid }}", birthDate: "{{ birthDate }}" }
          expect: { status: 200 }
          save: { "patients[name]": "{{ response.body.subject }}" }

  - then: '{string} is stored with birth date {date}'
    params: [name, birthDate]
    do:
      - expect.sql:
          db: db
          query: SELECT birth_date::text FROM patients WHERE subject = :subject
          params: { subject: "{{ patients[name] }}" }
          rows: [{ birth_date: "{{ birthDate }}" }]

  - when: 'the {role} opens the chart of {string}'
    params: [role, name]
    do:
      - http.request:
          method: GET
          path: "/v1/patients/{{ patients[name] }}/chart"
          bearer: "{{ vars.tokens[role] }}"
          expect: { status: 200 }
```

```gherkin
Feature: Front desk registration

  Scenario: A registered patient is persisted
    When the receptionist registers "Maya Day" born 1990-07-05
    Then "Maya Day" is stored with birth date 1990-07-05
```

### Step patterns

Patterns are standard Cucumber Expressions: `{string}` (quoted text), `{int}`, `{float}`, `{word}` and `{}`, plus custom parameter types declared as regexes under `types:`. Cucumber Expressions have no named placeholders, so `params:` names them in order, and each name becomes a variable for the step's expressions. As in Cucumber, matching ignores the keyword: `given`, `when`, `then` and `step` are interchangeable and only help readers. A project's definitions take precedence over rapide's built-in steps. Two project definitions matching the same sentence is an error.

A Gherkin doc string is available as the `docstring` variable. When its media type is `json`, or its text reads as a JSON object or list, it is parsed, and the `{{ }}` inside its strings are evaluated, so a doc string can hold matchers. Any other doc string is a text template. A data table is available as `table`: a list of maps keyed by the first row.

### Expressions

Everything inside `{{ }}` is a [CEL](https://cel.dev) expression. CEL is simple, has no side effects, is fast to evaluate and is widely used (Kubernetes, Envoy, Google Cloud IAM), so agents already know it. One language covers three jobs:

- **Templating**: `"{{ vars.tokens[role] }}"`, `"/v1/patients/{{ patients[name] }}/chart"`.
- **Extracting values**: `save: { "patients[name]": "{{ response.body.subject }}" }`. A save target is a variable name, optionally followed by `.field` or `[expression]`.
- **Matching**: see [Matching](#matching).

A string that is exactly one `{{ }}` keeps the value's type (number, list, map). A string that mixes text and expressions is interpolated as text.

Variables in scope:

- step parameters, by the names given in `params:`;
- values saved earlier in the scenario;
- `vars` from the system description;
- `response` (the last HTTP response: `status`, `headers`, `body`, `text`);
- `sut` (`url`, `port`, `host`), `project` (`root`), `run` (`id`, `dir`), `env` (environment variables), and later `world`;
- `scenario` (`name`, `feature`, `tags`);
- `request_headers`, a map the built-in steps send with every request;
- `uid` and `now` (a CEL timestamp). `uid` is 8 characters derived from the run's seed and the scenario's file and line, so `--seed` reproduces it.

Besides the CEL standard library and its string, encoder, math and list extensions, rapide adds the matchers below and `uuid4()`, which generates a random UUID (for idempotency keys).

### Built-in actions

| Action | Status | What it does |
|---|---|---|
| `http.request` | built | Calls the SUT (`path`) or any URL (`url`) with `method`, `query`, `headers`, `bearer`, and a `json` or raw `body`. It can check the response inline (`expect:`), repeat until it matches (`within:`), and `save:` values from it. |
| `expect.response` | built | Checks the last response: `status`, `headers` and `body` (a JSON subset). |
| `expect.value` | built | Checks any value, e.g. one saved earlier: `value` against `matches`. |
| `set` | built | Assigns scenario variables. |
| `webhook.send` | milestone 4 | `http.request` plus signing helpers (HMAC over the body, with a timestamp header). |
| `mock.stub` | milestone 4 | Gives a mocked dependency a response for one scenario: match on method, path, query, headers and JSON subset; respond with status, body, headers and delay. |
| `expect.call` / `expect.no_call` | milestone 4 | Checks the calls the SUT made to a mocked dependency: matcher, `count`, `within`. |
| `sql.exec` | milestone 3 | Seeds or changes data directly. |
| `expect.sql` | milestone 3 | Runs a query and compares rows: exact, subset or count. |
| `kafka.publish` | milestone 5 | Produces a message with key, headers and a JSON value. |
| `expect.kafka` / `expect.no_kafka` | milestone 5 | Checks messages produced on a topic since the scenario started. |

rapide checks every action's name and parameters when it loads the description, before anything runs, so a typo such as `stauts:` is reported with its file and line.

### Matching

Expected values are compared as subsets of maps: the listed keys must match, and others are ignored. Lists must have the same length and match item by item. Numbers compare by value, so `3` matches `3.0`. Values that vary use matcher functions in CEL: `{{ any() }}`, `{{ uuid() }}`, `{{ regex('^MRN-') }}`, `{{ gt(3) }}`, `{{ gte(3) }}`, `{{ lt(3) }}`, `{{ lte(3) }}`, `{{ len(2) }}`, `{{ absent() }}`. For anything else, `{{ check(_ > 0 && _ < 10) }}` takes a CEL predicate in which `_` is the actual value, e.g. `{{ check(_.exists(p, p.id == order.id)) }}` for "the list contains this order".

### Generic built-in steps

rapide ships a few technical sentences, so a team can write a first scenario before building its vocabulary. They are defined in YAML like any project step ([builtin.yaml](../internal/config/builtin.yaml)):

- `Given the request header {string} is {string}`
- `When I send a {word} request to {string}`, optionally followed by `with:` and a JSON doc string
- `Then the response status is {int}`
- `Then the response header {string} is {string}`
- `Then the response body matches:` with a JSON doc string, matchers allowed

Domain sentences defined in the project take precedence.

## Mocks and dependencies

```yaml
world:
  payments:
    kind: http-mock
    env: PAYMENTS_URL                   # local mode: injected as http://127.0.0.1:<port>
    hostname: payments-api              # docker mode: network alias
    strict: true                        # default
    defaults:
      - match: { method: GET, path: /health }
        respond: { status: 200 }
```

rapide runs each mock in-process as its own HTTP listener. Every request is recorded with a timestamp, the full request, the response given, and the scenario it was attributed to.

Attribution works in two modes:

- **Serial:** a call belongs to the scenario that is running.
- **Parallel:** a call belongs to the scenario whose trace ID is in its `traceparent` header. rapide stamps that ID on every trigger: HTTP requests, webhooks and Kafka headers.

A call with no trace ID while scenarios run in parallel fails the run with an explanation, so the result is never silently ambiguous.

## Evidence

```text
.rapide/out/
  .gitignore                  # written by rapide: run output stays out of version control
  latest -> <run-id>
  <run-id>/
    report.json               # source of truth: scenarios, steps, timings, failures
    junit.xml
    summary.md                # later: also appended to $GITHUB_STEP_SUMMARY
    sut.log
    scenarios/<nn>-<slug>/timeline.jsonl   # steps, actions, HTTP exchanges, SUT log lines, in time order
    scenarios/<nn>-<slug>/db-diff.json     # later, @serial only
```

rapide keeps the 20 most recent runs. Credentials in recorded headers (`authorization`, `cookie`) are shortened to their first 8 characters.

A failure in the terminal prints one block per failed scenario: the scenario and step with their file and line, the step definition and action with theirs, the error (`assertion` when the SUT misbehaved, `error` when the step itself could not run) with one line per mismatch, the last request and response, the SUT output printed during the scenario, and the path to its timeline. The run ends with a `rerun` command that selects the failed scenarios with the same seed.

When nothing can run, the output says why instead: each undefined step with its closest definitions and a snippet to define it, each configuration problem with its file and line, or the SUT's last output lines when it failed to start.

Exit codes: `0` all passed, `1` a scenario failed, `2` a configuration error or an undefined step, `3` the world or the SUT failed to start, `130` interrupted.

## CLI

```text
rapide run [paths...] [--tags expr] [--seed n] [--out dir] [--config file]
rapide check [paths...]  # load and resolve every step; no execution
rapide steps             # list the vocabulary with its sources
rapide actions           # list the built-in actions
```

A path is a `.feature` file or a folder, and `file:line` selects the scenario on that line (or the Examples row). `--tags` takes a Cucumber tag expression. `--seed` fixes the generated values such as `uid`. Discovery looks for `.rapide/rapide.yaml` from the current directory upwards.

Later: `--parallel N`, and `--keep-world` to leave containers running between local runs to save startup time.

## GitHub Action

```yaml
- uses: <org>/rapide@v1
  with:
    path: .rapide
    args: --tags "not @wip"
```

The action downloads the released binary, runs it, publishes the job summary, emits a failure annotation per failed step (pointing to the `.feature` line), and uploads `.rapide/out` as an artifact.

## Self-verification in this repository

rapide carries its own SUT, so every capability is proven without any external project:

- **`fakesut/`**: a small Go service. Today it is an in-memory orders API with bearer auth and an asynchronous confirmation. With later milestones it gains Postgres, a payments API it calls, signed payment webhooks, an outbound webhook, Kafka, and `traceparent` propagation (switchable off).
- **Bug switches**: `FAKESUT_BUGS=wrong-status,wrong-total,never-confirm,cancel-twice,skip-auth,crash`. Each one breaks a single behaviour.
- **`fakesut/.rapide/`**: scenarios that cover every built-in action and built-in step.
- **Go end-to-end tests** (`e2e/`): they build rapide, run it against the healthy fakesut and expect every scenario to pass. Then they run it with each bug switch and expect exactly the scenarios that observe the bug to fail, with the terminal output compared to a golden file (`e2e/testdata/*.golden`, normalised for ports, timings and run ids) and the first mismatch checked in `report.json`. Undefined steps, configuration errors and a crashing SUT have goldens too. A check that cannot fail proves nothing.
- **`make verify`**: one command for formatting, vet, unit tests and the end-to-end tests, documented in `AGENTS.md` as the way to check a change.

## Integrating glanis

- glanis keeps its rapide setup in its own repository, under `.rapide/`.
- The SUT is `services/core` in dev mode (`GLANIS_DEV=1`), run as a local command. Until milestone 3 it uses its default embedded PGlite database. From milestone 3 it runs against a Postgres container rapide owns, because PGlite can't be inspected from outside the process.
- Each run uses a fresh working directory, because dev mode writes its database and org signing keys under `.data/` next to the cwd.
- The first scenarios cover clinician and API journeys: registration, chart access across roles and clinics, and a walk-in visit from check-in to sign-off. They authenticate with the seeded dev bearer tokens. Audit events checked in Postgres come with milestone 3.
- Out of scope for now: patient-wallet journeys, which need an actor that runs `@glanis/patient-core`; OIDC sign-in, which needs a stateful OIDC provider mock; and anything that depends on time.

## Time (later)

Time drives a lot of backend behaviour (expiry, TTLs, retention, schedules), and black-box testing can't control it without the SUT's cooperation. A generic "set clock" endpoint is not the answer. rapide should offer SUTs a safe, well-designed way to take part:

- Small per-language libraries implement a clock that follows rapide's virtual time and fall back to the system clock otherwise. They enable themselves only from an explicit test-mode capability that rapide passes when it launches the SUT. A clock library must be unable to change time in production.
- rapide owns the virtual time and drives it with steps such as `Given it is 2027-01-01T09:00Z` and `When 31 days pass`. Advancing time also has to wake up the SUT's timers and schedulers, not only shift `now()`.
- Options to evaluate: a clock protocol over a socket or shared file, per-request time headers, and `libfaketime`-style injection for SUTs that can't change their code.

Until then, scenarios configure short durations through env.

## Prototype milestones

1. **Skeleton** (built). Go module, `cmd/rapide`, `AGENTS.md`, `make verify`, CI workflow on Linux and macOS.
2. **HTTP core** (built). Gherkin parsing (`cucumber/gherkin/go`), step patterns, CEL templating and matchers, `http.request`, `expect.response`, `expect.value` and `set`, local-command SUT with readiness, `report.json`, timelines, terminal output and JUnit. The fakesut is HTTP-only, with its bug-switch tests. First glanis scenarios in glanis's `.rapide/`.
3. **Postgres.** Container lifecycle on testcontainers-go, which handles Docker host discovery and cleanup through its reaper. Podman connects through its Docker-compatible socket. Then `sql.exec`, `expect.sql`, `@serial` diffs, and the glanis DB assertions. The Postgres module's snapshot and restore is a candidate for a later DB reset option.
4. **HTTP mocks.** Stubs, strict mode, `expect.call` and `expect.no_call`, webhooks in and out, env injection.
5. **Kafka.** Redpanda container, `kafka.publish` and `expect.kafka`, `traceparent` stamping and attribution, parallel scenarios.
6. **Packaging.** Docker-image and compose SUT modes, goreleaser, the GitHub Action, job summary and annotations.

## Open questions

- How DB diffs stay readable for wide or binary columns. For example, glanis stores audit events as byte preimages.
