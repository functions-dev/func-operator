# Scenario guide

This is the detailed companion to `SKILL.md`. It explains the scenario
lifecycle contract, the runner/profile composition, and walks through adding
a new scenario end to end. The source of truth is always the code in
`test/soak_e2e/framework/`; re-read it if this guide drifts.

## Why scenarios exist

Each suite (soak, load, stress, failover) runs a *composition* of scenario
instances for a configured duration. The same scenario code must support:

- **stable execution** — created once at the start, iterated until the run
  ends, deleted at cleanup;
- **recreating execution, same name** — create → iterate N times → delete →
  wait clean → repeat with the identical name (exercises full cleanup and
  re-creation cycles);
- **recreating execution, unique name** — same, but each creation gets a
  fresh name (grows cluster state, like users coming and going);
- **parallel iteration** — several invoke/verify workers per instance, and
  many instances at once.

The separation into the five steps is what makes this possible: the runners
own all orchestration (timing, naming, workers, shutdown, statistics), while
the scenario owns only the resource lifecycle of a single instance.

## The five steps in detail

```go
type Scenario interface {
	Name() string
	Create(ctx context.Context) error
	WaitReady(ctx context.Context) error
	Invoke(ctx context.Context) (*Invocation, error)
	Verify(ctx context.Context, inv *Invocation) error
	Delete(ctx context.Context) error
	WaitClean(ctx context.Context) error
}
```

### 1. `Create(ctx)`

- Create the scenario's resources (OBCs, sources, topics, deployments, ...).
- Pick instance names from the passed-in `instanceName` (the runner
  guarantees uniqueness); derive resource names from it so WaitClean can
  find them again.
- The runner calls `Delete` on failure, so `Create` does not need to roll
  back itself — but `Delete` must tolerate partially-created state
  (ignore NotFound).

### 2. `WaitReady(ctx)`

- Poll (e.g. `wait.PollUntilContextTimeout`, 2s interval) until the
  scenario can actually deliver events — for ObjectBucketSource that is the
  `OBCCredentialsAvailable`, `BucketNotificationSet` and
  `TestEventReceived` conditions.
- **Subscribe verification before returning.** For kafka sinks call
  `harnessSubscribe(topic)`: it blocks until the harness's partition
  consumers hold the topic, so no event dispatched after `WaitReady` can be
  missed. For function sinks the shared sink function already reports to the
  harness — nothing to do.

### 3. Iteration: `Invoke` + `Verify`

- `Invoke` sends one event into the pipeline and returns an `Invocation`
  carrying its unique marker. Today invocation means asking the harness to
  inject a fake S3 notification (`harnessInject(ctx, bucket, key)`) into the
  adapter (Kafka topic or HTTP endpoint, auto-detected); a scenario for a
  different event source would teach the harness to fake *its* upstream
  event instead.
- The key must be suite-wide unique and encode the instance:
  `fmt.Sprintf("%s/%06d/%s", instanceName, seq, rand.String(6))` with
  `seq` from an `atomic.Int64`.
- `Verify` asserts the marker reached the sink: poll
  `harnessCheck(ctx, key, env.Config.VerifyTimeout)` until the harness
  reports the key. Both methods must be goroutine-safe; several workers call
  them concurrently.
- Do not fail an iteration because `ctx` expired — the runner treats that as
  a clean shutdown; a genuine miss returns an error (or is tolerated in the
  failover profile, see `RunnerOpts.TolerateMissedEvents`).

### 4. `Delete(ctx)`

- Delete exactly what `Create` created; ignore NotFound; no waiting here.

### 5. `WaitClean(ctx)`

- Poll until every resource is **gone** (Get → NotFound). This gates
  same-name recreation, so it must be a real check, not a fire-and-forget
  delete. Include derived resources (ConfigMaps/Secrets named after an OBC,
  KafkaTopics in the kafka namespace, ...).

## Runners and profiles

`RunStable(ctx, env, factory, suffix)` and
`RunRecreate(ctx, env, factory, RecreateOpts{...})` implement the two
execution shapes; they:

- name instances `stable-<factory.Name()><suffix>` /
  `recreate-<factory.Name()>[-rand]` (so stable and recreating instances of
  the same factory never collide);
- run `ParallelInvocations` iteration workers per stable instance;
- bound everything by the activity context, then clean up with a **fresh**
  15-minute context so cancellation cannot starve cleanup;
- count delivered/missed events on the `Environment` and treat
  `ctx.Err()`-caused failures as clean shutdown.

The profiles (`framework/profiles.go`) compose runners:

- `soakComposition` — one stable + one same-named recreating + one
  unique-named recreating instance per scenario kind. Keep it small; it runs
  for hours.
- `loadComposition` — `LoadInstances` stable instances per kind plus the
  soak composition; scaled up by `SOAK_LOAD_INSTANCES` and parallel
  invocations.
- `stressComposition` — grows the instance count every `SOAK_STRESS_STEP`.
- `RunFailoverProfile` — load composition plus the chaos goroutine
  (`RunFailoverChaos`) that deletes the adapter pods at random intervals;
  missed events are tolerated up to `SOAK_MAX_MISSED_RATIO`.

A new scenario is wired in by adding `g.Go(func() error { return
RunStable(ctx, env, NewMyFactory(), suffix) })` (and/or `RunRecreate`) calls
to the compositions.

## The harness (`test/soak_e2e/verifier/`)

A single in-cluster deployment per suite run (image built on the fly) that
decouples the tests — which run off-cluster and cannot reach Kafka — from
the eventing infrastructure:

- `POST /inject?bucket=&key=` — produce a fake S3 notification to the
  adapter (Kafka topic or direct HTTP POST, per the detected adapter mode).
- `POST /record` — record keys (used by the shared sink function).
- `POST /subscribe?topic=` — start partition consumers for a sink topic
  (blocks until they are live; only `soak-` prefixed topics).
- `GET /check?key=` — has this key been recorded?

When adding a new scenario for a different event source (not S3), extend the
harness to fake that source's upstream events, keeping the inject/record/
check API shape. Payload formats must mimic the real producer exactly —
see the `s3:` prefix war story in the payload test
(`verifier/payload_test.go`).

## Worked skeleton

```go
// framework/myfeature_scenario.go
package framework

// MyFeatureFactory creates scenarios for the new <feature> eventing path.
type MyFeatureFactory struct{}

func NewMyFeatureFactory() ScenarioFactory { return &MyFeatureFactory{} }

func (f *MyFeatureFactory) Name() string { return "my-feature" }

func (f *MyFeatureFactory) NewScenario(env *Environment, instanceName string) Scenario {
	return &myFeatureScenario{env: env, name: instanceName}
}

type myFeatureScenario struct {
	env  *Environment
	name string
	seq  atomic.Int64
	// resource names filled in by Create
}

func (s *myFeatureScenario) Name() string { return s.name }

func (s *myFeatureScenario) Create(ctx context.Context) error {
	// create resources; derive names from s.name; keep them for Delete.
	return nil
}

func (s *myFeatureScenario) WaitReady(ctx context.Context) error {
	// poll readiness conditions; harnessSubscribe(topic) if kafka-verified.
	return nil
}

func (s *myFeatureScenario) Invoke(ctx context.Context) (*Invocation, error) {
	key := fmt.Sprintf("%s/%06d/%s", s.name, s.seq.Add(1), rand.String(6))
	// send the fake upstream event (harness /inject or similar)
	return &Invocation{Key: key}, nil
}

func (s *myFeatureScenario) Verify(ctx context.Context, inv *Invocation) error {
	seen, err := harnessCheck(ctx, inv.Key, s.env.Config.VerifyTimeout)
	if err != nil && !seen {
		return fmt.Errorf("verifying key %s of scenario %s: %w", inv.Key, s.name, err)
	}
	if !seen {
		return fmt.Errorf("scenario %s did not receive event for key %s within %s",
			s.name, inv.Key, s.env.Config.VerifyTimeout)
	}
	return nil
}

func (s *myFeatureScenario) Delete(ctx context.Context) error {
	// delete; ignore NotFound.
	return nil
}

func (s *myFeatureScenario) WaitClean(ctx context.Context) error {
	// poll until every created resource is NotFound (see
	// objectBucketSourceScenario.WaitClean for the pattern).
	return nil
}
```

Then add to `profiles.go`:

```go
g.Go(func() error {
	return RunStable(ctx, env, NewMyFeatureFactory(), "")
})
g.Go(func() error {
	return RunRecreate(ctx, env, NewMyFeatureFactory(), env.recreateOpts(false))
})
```

## Known pitfalls (learned the hard way)

- NooBaa event names have **no `s3:` prefix**; subscription patterns do.
- Deployments have no `Ready` condition — wait for `Available`.
- The adapter's effective `NOTIFICATIONS_MODE` lives in the ConfigMap
  `objectbucket-notifications-adapter-config`, not the deployment env.
- Do not use a Kafka consumer group for the dynamically growing set of
  sink topics: rebalances silently lose in-flight events. The harness uses
  per-partition consumers; subscribe is synchronous.
- Short `SOAK_DURATION` values (< `SOAK_VERIFY_TIMEOUT`) mask
  verification failures as clean shutdowns — smoke runs should be at least
  `VerifyTimeout + a few iterations` long.
- Framework helpers return errors (no Ginkgo/Gomega); the suites convert
  them to assertions at the top level only.
