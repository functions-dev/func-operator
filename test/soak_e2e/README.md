# Soak / Load / Stress / Failover E2E Suites

This directory contains long-running e2e suites that exercise the
ObjectBucketSource eventing pipeline under sustained, scaled and chaotic
conditions. Unlike `test/sources_e2e` (which runs short, isolated specs), each
suite here runs a set of **scenarios** for a defined length of time against an
OpenShift cluster with NooBaa and the `objectbucket-notifications-adapter`
(Kafka or HTTP mode), and a Strimzi Kafka cluster for the kafka-sink scenarios
(the same prerequisites as the sources e2e suite; see
[CONTRIBUTING.md](../../CONTRIBUTING.md#sources-e2e-tests-objectbucketsource)
and [hack/noobaa-kafka-connection-setup.sh](../../hack/noobaa-kafka-connection-setup.sh)).

| Suite | Make target | Default duration | Composition |
|---|---|---|---|
| soak | `make test-soak-e2e` | 4h | stable scenarios + same-named recreating scenarios + unique-named recreating scenarios |
| load | `make test-load-e2e` | 1h | same scenarios as soak, `SOAK_LOAD_INSTANCES` per kind, multiple parallel invocations |
| stress | `make test-stress-e2e` | 1h | like load, every 10m the number of scenarios increases |
| failover | `make test-failover-e2e` | 1h | like load, plus a chaos process randomly deleting the adapter pods |

Every suite is a separate Ginkgo binary; they are executed individually and
share no state.

## Scenarios

A scenario is a reusable e2e test with a five-step lifecycle (see
`framework/scenario.go`). To add coverage for a new feature, follow the
`soak-scenarios` skill (`.agents/skills/soak-scenarios/`), which explains
the lifecycle contract and how to wire a new scenario into the suites.

1. **Creation** (`Create`) – create the scenario's resources
2. **Readiness** (`WaitReady`) – wait until the scenario can deliver events
3. **Iteration** – `Invoke` (send an event into the pipeline) + `Verify`
   (assert it reached the sink); both are safe for concurrent use, so
   iterations can run in parallel
4. **Deletion** (`Delete`) – delete the scenario's resources
5. **Cleanup check** (`WaitClean`) – wait until the resources are really gone
   (so a same-named scenario can be created again)

The runners in `framework/runner.go` compose the steps:

* **Stable runner** – creation/readiness happens just at the start, then
  iterations repeat (with `SOAK_PARALLEL_INVOCATIONS` parallel workers) until
  the end of the test, then deletion/cleanup runs in the test cleanup.
* **Recreating runner** – repeatedly creates a scenario, runs a limited number
  of iterations (`SOAK_RECREATE_ITERATIONS`), deletes it and waits for its
  cleanup, until the end of the test. Both a **same-name** variant (every
  creation reuses the name, which exercises the full cleanup/recreate cycle)
  and a **unique-name** variant (every creation gets a fresh name, which grows
  the cluster state) are supported.

Available scenarios (see `framework/scenario.go`):

* **`obs-fn-sink`** – an ObjectBucketSource with a function as a sink. The
  sink is the suite's shared `soak-sink` function, which forwards every
  received S3 record to the harness for verification.
* **`obs-kafka-sink`** – an ObjectBucketSource with a Kafka topic as a sink
  (`kafka:<topic>`). Each scenario instance creates its own topic
  (`soak-sink-*`); the harness consumes it for verification.

## Invocation and verification

Instead of uploading into an S3 bucket and scraping function pod logs (like
`test/sources_e2e` does), the suites use the in-cluster **harness** deployed by
each suite run (`verifier/main.go`, image built and pushed on the fly):

* **Invocation** – the harness injects fake S3 notifications into the
  adapter, which dispatches them exactly like real NooBaa notifications
  (same bucket-name resolution, event filtering and sink dispatch), so the
  whole adapter/operator path is exercised without the S3 write path and
  without a per-scenario uploader function. The delivery mode is detected
  from the adapter deployment's `NOTIFICATIONS_MODE` at setup: in **Kafka**
  mode the harness produces into the notifications topic
  (`mcg-adapter-notifications`) the adapter consumes; in **HTTP** mode it
  POSTs directly to the adapter notifications endpoint
  (`objectbucket-notifications-adapter-notifications` service). Every
  injected event carries a suite-wide unique object key.
* **Verification** – the sink function (HTTP sinks) and a Kafka consumer
  (Kafka sinks) report the delivered object keys back to the harness; the
  tests ask the harness whether a specific key arrived, which makes
  verification independent of pod logs and safe to run in parallel.

The test host never talks to Kafka directly (the Kafka bootstrap service is
not reachable from outside the cluster); all Kafka interaction happens in the
harness pod. The tests reach the harness through an OpenShift Route.

## Failover

The failover suite runs an additional chaos process that deletes the
`objectbucket-notifications-adapter` pods at random intervals
(`SOAK_FAILOVER_MIN_INTERVAL`..`SOAK_FAILOVER_MAX_INTERVAL`). Because a pod
kill mid-processing can legitimately lose an event (the adapter commits the
Kafka offset after dispatching), the failover suite tolerates missed events up
to `SOAK_MAX_MISSED_RATIO` (default 20%) instead of failing immediately; the
ratio is asserted at the end of the run.

## Configuration

All knobs are environment variables (defaults in parentheses):

| Variable | Meaning |
|---|---|
| `SOAK_DURATION` | activity phase duration (soak: 4h, others: 1h) |
| `SOAK_ITERATION_INTERVAL` | pause between iterations of one worker (10s) |
| `SOAK_VERIFY_TIMEOUT` | how long an event may take to reach the sink (2m) |
| `SOAK_RECREATE_ITERATIONS` | iterations per creation of a recreating scenario (3) |
| `SOAK_LOAD_INSTANCES` | scenario instances per kind in the load composition (10) |
| `SOAK_PARALLEL_INVOCATIONS` | parallel invoke/verify workers per stable scenario (3) |
| `SOAK_STRESS_STEP` | stress growth interval (10m) |
| `SOAK_STRESS_STEP_INSTANCES` | scenarios added per stress step (2) |
| `SOAK_STRESS_MAX_INSTANCES` | maximum total scenarios in the stress suite (50) |
| `SOAK_FAILOVER_MIN_INTERVAL` / `SOAK_FAILOVER_MAX_INTERVAL` | chaos interval range (1m / 5m) |
| `SOAK_MAX_MISSED_RATIO` | tolerated miss ratio in the failover suite (0.2) |
| `SOAK_TOLERATE_MISSED_EVENTS` | treat missed events as warnings (failover default: true) |
| `SOAK_SKIP_CLEANUP` | leave all resources in place for debugging (false) |
| `E2E_OPERATOR_NAMESPACE` | namespace of the operator and the adapter (`func-operator-system`) |
| `SOAK_KAFKA_NAMESPACE` / `SOAK_KAFKA_CLUSTER` / `SOAK_KAFKA_BOOTSTRAP` | Strimzi Kafka location (`kafka` / `my-cluster` / `my-cluster-kafka-bootstrap.kafka.svc:9095`) |
| `SOAK_NOTIFICATIONS_TOPIC` | topic the adapter consumes (`mcg-adapter-notifications`) |
| `SOAK_GOARCH` | target architecture of the harness image (`amd64`) |

Example – a quick smoke run of the soak composition:

```bash
E2E_OPERATOR_NAMESPACE=openshift-serverless-functions \
SOAK_DURATION=10m SOAK_RECREATE_ITERATIONS=1 \
make test-soak-e2e
```

## Layout

```
test/soak_e2e/
├── README.md        this file
├── verifier/        the in-cluster harness (image built on the fly)
├── framework/       scenario abstraction, runners, profiles, infrastructure
├── soak/            the soak suite (make test-soak-e2e)
├── load/            the load suite (make test-load-e2e)
├── stress/          the stress suite (make test-stress-e2e)
└── failover/        the failover suite (make test-failover-e2e)
```
