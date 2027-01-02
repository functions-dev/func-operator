---
name: soak-scenarios
description: Extend the soak/load/stress/failover e2e suites (test/soak_e2e) with new scenarios to cover new func-operator features, event sources, or sink kinds. Use when adding or modifying test coverage in the long-running e2e suites, implementing new Scenario implementations, or wiring them into the profiles.
---

# Soak/load/stress/failover scenario development

The `test/soak_e2e/` suites exercise the eventing pipeline under sustained,
scaled and chaotic conditions. Every feature covered there is modeled as a
**scenario**: a reusable e2e test whose five lifecycle steps are composed
differently by each suite (soak, load, stress, failover). When a new feature
needs long-running coverage, you add a scenario — not a new suite.

Read these before starting, in this order:

1. `test/soak_e2e/README.md` — suite design, the in-cluster harness, the
   `SOAK_*` configuration knobs, cluster prerequisites.
2. `references/scenario-guide.md` (in this skill) — the scenario lifecycle
   contract in detail, with a worked skeleton for a new scenario.
3. `test/soak_e2e/framework/scenario.go` — the `Scenario` /
   `ScenarioFactory` interfaces and the two existing scenario
   implementations (function sink, kafka sink) as reference code.
4. `test/soak_e2e/framework/runner.go` and `profiles.go` — how the steps are
   composed into stable/recreating runners and suite profiles.

## The scenario contract (summary)

A scenario is created through a `ScenarioFactory` (one factory per scenario
kind, many concurrent instances per suite). Each instance has five steps:

| Step | Method | Notes |
|---|---|---|
| Creation | `Create(ctx)` | Must tolerate partial failure; `Delete` cleans up what exists |
| Readiness | `WaitReady(ctx)` | Poll until events can flow; subscribe verification **before** returning |
| Iteration | `Invoke(ctx)` + `Verify(ctx, inv)` | Concurrency-safe; every invocation carries a suite-wide unique key |
| Deletion | `Delete(ctx)` | Must be idempotent (ignore NotFound) so partial creations clean up |
| Cleanup check | `WaitClean(ctx)` | Must confirm resources are **really gone** before returning |

The runners (`RunStable`, `RunRecreate`) already handle: naming
(`stable-<factory>-<suffix>`, `recreate-<factory>[-rand]`), parallel
iteration workers, activity-phase deadlines, shutdown handling, statistics,
and cleanup with a fresh context. **Do not re-implement any of that in the
scenario** — implement only the five steps.

## Hard rules

- **Verify through the harness, never through pod logs.** Function sinks
  report to `POST /record`; kafka sinks are consumed by the harness's
  partition consumers (topic prefix `soak-`). See `test/soak_e2e/verifier/`.
- **S3 event names carry no `s3:` prefix** (NooBaa format, e.g.
  `"ObjectCreated:Put"`). `eventmatch.MatchEvent` strips the prefix from the
  subscription *pattern* only. There is a regression test pinning the
  payload (`verifier/payload_test.go`) — extend it if you touch the format.
- **`Invoke`/`Verify` must be safe for concurrent use** (use an atomic
  sequence counter; keys embed instance name + sequence + random suffix).
- **Honor `ctx`**: return promptly when it is cancelled; never start a new
  iteration round after `ctx.Err() != nil`.
- **`WaitClean` must wait for NotFound**, not just issue a delete —
  same-named recreation depends on it.
- Test setup helpers must read the effective adapter configuration from the
  **adapter ConfigMap** (`objectbucket-notifications-adapter-config`), not
  the deployment env (the ConfigMap overrides it).
- `kubectl wait --for=condition=Ready` does not work on Deployments (they
  only have `Available`/`Progressing`) — use `--for=condition=Available`.

## Workflow

1. Implement the scenario and its factory in
   `test/soak_e2e/framework/` (put new scenario kinds in their own file,
   e.g. `myfeature_scenario.go`; today the two ObjectBucketSource scenarios
   live in `scenario.go` next to the interfaces).
2. Wire it into `soakComposition`/`loadComposition`/
   `stressComposition` in `profiles.go` — decide whether it runs stable,
   recreating (same-name and/or unique-name), or both. Keep the soak
   profile small (it runs for hours); scale via the load composition.
3. If the invocation or verification needs new harness capabilities, extend
   `test/soak_e2e/verifier/main.go` (keep its HTTP API backward compatible)
   and its unit tests.
4. Add unit tests for any embedded/generated source or payload
   (`go/format.Source` validation, payload round-trip against the real
   matcher code like `verifier/payload_test.go` does with
   `internal/objectbucketsource/eventmatch`).
5. Verify locally:

```bash
go vet ./test/soak_e2e/...
go test ./test/soak_e2e/framework/ ./test/soak_e2e/verifier/
golangci-lint run ./test/soak_e2e/...
```

6. Smoke-run against the OpenShift cluster (adjust
   `E2E_OPERATOR_NAMESPACE`; see README for prerequisites):

```bash
E2E_OPERATOR_NAMESPACE=openshift-serverless-functions \
SOAK_DURATION=10m SOAK_RECREATE_ITERATIONS=1 \
make test-soak-e2e
```

Debug with `SOAK_SKIP_CLEANUP=true` (keep resources) and
`SOAK_TOLERATE_MISSED_EVENTS=true` (keep running past missed events); the
expected healthy result is `N events delivered, 0 missed`.

7. Update `test/soak_e2e/README.md` when you add scenarios or change
   harness behavior.
