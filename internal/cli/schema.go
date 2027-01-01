package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"

	"github.com/Carglass/rapide/internal/actions"
	"github.com/Carglass/rapide/internal/capability"
	"github.com/Carglass/rapide/internal/proxy"
	"github.com/Carglass/rapide/internal/runner"
)

func printSchema(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rapide schema", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return runner.ExitConfig
	}

	reg := actions.NewRegistry()
	proxy.RegisterAction(reg, map[string]*proxy.Instance{})

	if *asJSON {
		doc := map[string]any{
			"config_version":              0,
			"capability_protocol_version": capability.ProtocolVersion,
			"goals": map[string]any{
				"verify_change": map[string]any{
					"summary":  "Keep the system up in a live session, drive one-off actions or steps, observe before asserting, and promote verified flows into scenarios.",
					"commands": []string{"status", "up", "do", "step", "logs", "restart", "reset", "promote", "down"},
				},
				"guard_regressions": map[string]any{
					"summary":  "Run committed Gherkin scenarios locally or in CI with vacuity enforcement, provenance hashing, and fault-sensitivity proofs.",
					"commands": []string{"run", "check", "prove"},
				},
			},
			"config_keys":         []string{"version", "sut", "participants", "proxies", "capabilities", "faults", "vars", "types", "steps"},
			"universal_modifiers": actions.UniversalModifiers(),
			"builtin_actions":     reg.Specs(),
			"matchers": []string{
				"any()", "absent()", "uuid()", "regex(pattern)",
				"gt(n)", "gte(n)", "lt(n)", "lte(n)", "len(n)", "check(predicate_on__)",
			},
			"scope_variables": []string{
				"vars", "env", "project.root", "run.id", "run.dir",
				"sut", "participants.<name>", "proxies.<name>",
				"scenario", "uid", "now", "observation", "response",
				"docstring", "table", "request_headers",
			},
			"capability_protocol": map[string]any{
				"transport":            "NDJSON JSON-RPC 2.0 over stdin/stdout (stderr captured to log & timeline)",
				"methods":              []string{"manifest", "invoke", "reset", "shutdown"},
				"lifecycles":           []string{"oneshot", "scenario", "run"},
				"retryable_error_code": capability.RetryableErrorCode,
				"invoke_envelope":      []string{"observation", "events", "artifacts", "evidence", "gaps", "coverage"},
				"forbidden_keys":       []string{"passed", "pass", "ok", "failed", "verdict", "success"},
				"hard_line_rule":       "Capabilities return observations, never verdicts. Kernel evaluates expect:/within:/for:.",
				"verdict_rule":         "In live sessions, observing without --expect is reported as OBSERVED; only evaluated expectations are VERIFIED. In scenarios, 0 assertions fails as vacuous.",
				"vacuity_rule":         "Every Then step (and And/But under Then) and every scenario must evaluate at least one expectation.",
				"provenance_field":     "report.json records verifier_hash over config, steps, features, and capability manifests/scripts.",
			},
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(doc); err != nil {
			fmt.Fprintln(stderr, err)
			return runner.ExitConfig
		}
		return 0
	}

	fmt.Fprint(stdout, schemaMarkdown)
	return 0
}

const schemaMarkdown = `# rapide schema — malleable black-box verifier

## Two goals, one stone kernel
- **Verify a change (live session):** Keep participants, proxies, and capabilities running across actions.
  Start with ` + "`rapide status`" + ` to orient, then ` + "`rapide up`" + `, ` + "`rapide do`" + ` / ` + "`rapide step`" + `, ` + "`rapide logs`" + `, ` + "`rapide restart`" + `, ` + "`rapide reset`" + `, ` + "`rapide promote`" + `, ` + "`rapide down`" + `.
  Observing without ` + "`--expect`" + ` is reported as ` + "`OBSERVED`" + `; only an evaluated expectation is ` + "`VERIFIED`" + `.
- **Guard against regressions (committed scenarios):** Run Gherkin suites with ` + "`rapide run`" + `, ` + "`rapide check`" + `, ` + "`rapide prove`" + `.
  Every ` + "`Then`" + ` step and every scenario must evaluate at least one expectation (vacuity fails).
- **Clay vs. Stone:** ` + "`.rapide/`" + ` (scenarios, steps, participants, stdio capabilities) is clay; the Go kernel is stone.
  Capabilities return observations, NEVER pass/fail verdicts.
- **A good setup:** the behaviours that matter to the project are covered by scenarios,
  and ` + "`rapide prove`" + ` shows that each check can fail.

## Quick start for coding agents (verifying a change)
  rapide status                                           # instant overview: services, proxies, caps, scenarios, live session
  rapide actions                                          # list every action and its typed parameters
  rapide up                                               # start participants, proxies, and capabilities in a live session
  rapide do http.request method=POST path=/orders \
    bearer='{{ vars.token }}' json='{"customer":"Ada","sku":"book","qty":2}' \
    --save 'order={{ response.body }}'                    # OBSERVED (no --expect)
  rapide do http.request path='/orders/{{ order.id }}' \
    bearer='{{ vars.token }}' \
    --expect '{"status":200,"body":{"status":"confirmed"}}' \
    --within 3s                                           # VERIFIED (kernel polls until match)
  rapide step 'Given I am signed in'                      # reuse existing project step definitions in the live session
  rapide promote --name "My verified behaviour"           # export verified session steps as a Gherkin scenario
  rapide restart                                          # rebuild/restart SUT after editing code (starts a fresh segment)
  rapide logs                                             # view SUT / participant / capability logs
  rapide down                                             # stop the live session and tear down its process tree

## Layout (.rapide/)
  .rapide/rapide.yaml        system description (participants, proxies, capabilities, faults, steps)
  .rapide/steps/*.yaml       optional step definitions split by domain
  .rapide/features/*.feature Gherkin scenarios
  .rapide/out/latest/        report.json, junit.xml, participant logs, scenarios/*/timeline.jsonl
  .rapide/out/session.json   active live session metadata (gitignored automatically)

## rapide.yaml top-level keys (version: 0)
  A live session keeps the config it started with: after editing .rapide/, run ` + "`rapide up --replace`" + `
  (` + "`rapide restart`" + ` restarts processes but does not reload the config).

  version: 0

  # Optional: long-lived processes supervised by rapide (zero participants is valid for CLI/build suites).
  participants:
    mock_oidc:
      command: [node_modules/.bin/tsx, "{{ project.root }}/.rapide/mocks/oidc.ts"]
      workdir: fresh                  # "" (project root), "fresh" (empty temp dir), or path
      inherit_env: [PATH, HOME]       # explicit allowlist (globs allowed); omit to inherit all
      port: auto                      # allocates a free loopback port -> participants.mock_oidc.port/url
      env:
        PORT: "{{ participants.mock_oidc.port }}"
      ready:                          # one of: path (HTTP), tcp (true or host:port), command, none: true
        path: /health
        status: 200
        timeout: 30s

  # Optional: thin kernel-owned HTTP recording proxies (started after service participants, before sut).
  proxies:
    oidc:
      target: "{{ participants.mock_oidc.url }}"

  # Optional shorthand for participants.sut with role: sut (unexpected exit stops remaining scenarios).
  sut:
    command: [go, run, .]
    inherit_env: [PATH, HOME]
    env:
      PORT: "{{ sut.port }}"
      OIDC_URL: "{{ proxies.oidc.url }}"
    ready:
      path: /health
      timeout: 60s

  # Optional: project-local capabilities (NDJSON JSON-RPC 2.0 over stdin/stdout).
  capabilities:
    checks:
      command: [node_modules/.bin/tsx, ".rapide/capabilities/checks.ts"]
      inherit_env: [PATH, HOME]
      timeout: 120s

  # Optional: declared injectable defects proved by ` + "`rapide prove`" + `.
  faults:
    - name: wrong-total
      env: { APP_BUGS: wrong-total }
      expect_fail: ["A new order is pending with its total"]

  vars: { ... }                       # accessible in CEL as vars.* (supports {{ project.root }} / {{ env.* }} templates)
  types: { role: "nurse|physician" }  # Cucumber Expressions custom parameter types
  steps:                              # each step is one of given: / when: / then:
    - given: 'I am signed in as {word}'
      params: [user]
      do:
        - set: { token: "{{ vars.tokens[user] }}" }
    - when: 'I run {word}'
      params: [task]
      do:
        - checks.run:
            task: "{{ task }}"
            expect: { exit_code: 0 }
            within: 5s                # optional retry-until-match deadline
            for: 500ms                # optional quiet window (must stay matching)
            save: { "last_run": "{{ observation }}" }
    - then: 'it printed {string}'     # a then: step must evaluate at least one expectation
      params: [text]
      do:
        - expect.value: { value: "{{ last_run.stdout }}", matches: "{{ text }}" }

## Universal modifiers (every observing action & capability action)
  expect: <value/subset/matcher>  kernel evaluates match.Match("$", expected, observation)
  within: <duration>              exponential-backoff retry until expect matches (requires expect)
  for:    <duration>              quiet window: observation must stay matching (requires expect)
  save:   { target: "{{ ... }}" } assign scenario variables; {{ observation }} is in scope

## Core & bundled actions (run ` + "`rapide actions`" + ` for full parameter details)
  set              assign scenario variables
  expect.value     check any CEL value against matches
  expect.last      check the most recent observation against matches (persists across steps)
  http.request     bundled HTTP observation (also aliases {{ response }})
  expect.response  check the last HTTP observation ({status, headers, body, text})
  proxy.calls      observe HTTP calls recorded by a kernel proxy

## CEL scope & matchers (inside {{ ... }})
  Scope:    step params, saved names, vars, env, project.root, run.{id,dir},
            sut.{url,port,host,dir}, participants.<name>.{url,port,host,dir},
            proxies.<name>.{url,port,host}, scenario.{name,feature,uri,line,tags},
            uid (seeded 8-char), now (UTC timestamp), observation, response, docstring, table
  Helpers:  uuid4()
  Matchers: any(), absent(), uuid(), regex('...') (unanchored substring match; use ^...$ for full),
            gt(n), gte(n), lt(n), lte(n), len(n), check(<CEL predicate where _ is the actual value>)
  Table:    Gherkin data tables become list<map<string, any>> keyed by the first (header) row.

## Capability protocol (NDJSON JSON-RPC 2.0 over stdin/stdout, protocol_version: 1)
  Each line on stdin is one JSON-RPC request; write one JSON-RPC response line on stdout.
  Write diagnostic logs to stderr only (captured to cap-<name>.log and timeline.jsonl).

  1. method: "manifest", params: {}
     result:
       {
         "protocol_version": 1,
         "name": "checks",
         "description": "Runs project verification commands",
         "lifecycle": "oneshot",   // "oneshot" (default) | "scenario" | "run"
         "actions": [
           {
             "name": "checks.run", // MUST start with "<capability_name>."
             "description": "Run a named check and return structured exit/output observation",
             "params": {
               "task": { "type": "string", "required": true, "description": "Task name" }
             },
             "returns": "{ exit_code: int, stdout: string, stderr: string, duration_ms: int }"
           }
         ]
       }

  2. method: "invoke", params: { "action": "checks.run", "params": {...}, "context": {...} }
     context includes: run_id, seed, uid, trace_id, traceparent, scenario,
                       project_root, run_dir, scenario_dir, sut, participants, proxies
     (Return JSON-RPC error code -32001 for transient errors that should retry under within:.)
     result (ONLY these top-level keys are allowed — never "passed"/"ok"/"verdict"):
       {
         "observation": { "exit_code": 0, "stdout": "...", "duration_ms": 420 },
         "events":      [{ "kind": "checks.run", "data": { "task": "lint" } }],
         "artifacts":   [{ "name": "lint.log", "media_type": "text/plain", "text": "..." }], // or "base64": "..."
         "evidence":    { "command": "pnpm lint", "exit_code": 0 },
         "gaps":        ["optional string describing an unverified evidence gap (shown in terminal & report.json)"],
         "coverage":    [{ "surface": "ci.job", "id": "lint" }]
       }

  3. method: "reset", params: { "scenario": {...} }   // sent before each scenario for lifecycle: "run"
  4. method: "shutdown", params: {}                    // best-effort before closing stdin

## Minimal Node/TypeScript capability skeleton (~20 lines, zero dependencies)
  import * as readline from "node:readline";
  const rl = readline.createInterface({ input: process.stdin });
  rl.on("line", async (line) => {
    if (!line.trim()) return;
    const req = JSON.parse(line);
    const reply = (result: unknown) => process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result }) + "\n");
    if (req.method === "manifest") {
      return reply({
        protocol_version: 1, name: "demo", lifecycle: "oneshot",
        actions: [{ name: "demo.ping", params: { msg: { type: "string", required: true } }, returns: "{ echo: string }" }],
      });
    }
    if (req.method === "invoke") return reply({ observation: { echo: req.params.params.msg } });
    if (req.method === "shutdown") { reply({}); process.exit(0); }
    process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, error: { code: -32601, message: "method not found" } }) + "\n");
  });
`
