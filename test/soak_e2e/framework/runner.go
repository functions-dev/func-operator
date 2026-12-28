/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package framework

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	k8srand "k8s.io/apimachinery/pkg/util/rand"

	"github.com/functions-dev/func-operator/test/utils"
)

// RunnerOpts tunes how a runner executes a scenario's iteration phase.
type RunnerOpts struct {
	// ParallelInvocations is how many invoke/verify workers run in parallel
	// per scenario instance.
	ParallelInvocations int
	// IterationInterval is the pause between successive invocations of one
	// worker.
	IterationInterval time.Duration
	// TolerateMissedEvents turns verification timeouts into recorded misses
	// instead of errors (see Config.TolerateMissedEvents).
	TolerateMissedEvents bool
}

// runnerOpts builds the runner options from the suite configuration.
func (env *Environment) runnerOpts() RunnerOpts {
	return RunnerOpts{
		ParallelInvocations:  env.Config.ParallelInvocations,
		IterationInterval:    env.Config.IterationInterval,
		TolerateMissedEvents: env.Config.TolerateMissedEvents,
	}
}

// RunStable runs a single stable scenario instance: it is created and made
// ready once, the iteration phase (invoke + verify, possibly with multiple
// parallel workers) repeats until ctx is done, and the deletion/cleanup
// happens at the end (with its own timeout, so cancellation cannot starve
// cleanup).
func RunStable(ctx context.Context, env *Environment, factory ScenarioFactory, suffix string) error {
	scenario := factory.NewScenario(env, "stable-"+factory.Name()+suffix)

	if err := scenario.Create(ctx); err != nil {
		// A shutdown cutting Create short is not a failure; clean up either
		// way so a half-created scenario does not leak.
		err = fmt.Errorf("stable scenario %s: %w", scenario.Name(), err)
		_ = cleanupScenario(env, scenario)
		if ctx.Err() != nil {
			return nil //nolint:nilerr // shutting down
		}
		return err
	}
	if err := scenario.WaitReady(ctx); err != nil {
		err = fmt.Errorf("stable scenario %s: %w", scenario.Name(), err)
		_ = cleanupScenario(env, scenario)
		if ctx.Err() != nil {
			return nil //nolint:nilerr // shutting down
		}
		return err
	}
	defer func() {
		if err := cleanupScenario(env, scenario); err != nil {
			env.Logf("stable scenario %s: %v", scenario.Name(), err)
		}
	}()

	g := &group{}
	opts := env.runnerOpts()
	workers := max(opts.ParallelInvocations, 1)
	for i := 0; i < workers; i++ {
		g.Go(func() error {
			return iterate(ctx, env, scenario, opts)
		})
	}
	return errors.Join(g.Wait()...)
}

// RecreateOpts tunes RunRecreate.
type RecreateOpts struct {
	RunnerOpts
	// Iterations is how many invoke/verify iterations each creation performs
	// before being deleted again.
	Iterations int
	// UniqueName gives every creation a fresh name; when false, every
	// creation reuses the same name (relying on WaitClean between rounds).
	UniqueName bool
}

// RunRecreate runs a recreating scenario: it repeatedly creates a scenario
// instance, iterates it a limited number of times, deletes it and waits for
// its cleanup, until ctx is done. Depending on UniqueName the instances are
// either always named the same or get a per-creation unique name.
func RunRecreate(ctx context.Context, env *Environment, factory ScenarioFactory, opts RecreateOpts) error {
	baseName := "recreate-" + factory.Name()

	for round := 0; ; round++ {
		if ctx.Err() != nil {
			return nil
		}

		instanceName := baseName
		if opts.UniqueName {
			instanceName = baseName + "-" + strings.ToLower(k8srand.String(6))
		}
		scenario := factory.NewScenario(env, instanceName)

		if err := scenario.Create(ctx); err != nil {
			err = fmt.Errorf("recreating scenario %s (round %d): %w", scenario.Name(), round, err)
			_ = cleanupScenario(env, scenario)
			if ctx.Err() != nil {
				return nil //nolint:nilerr // shutting down
			}
			return err
		}
		if err := scenario.WaitReady(ctx); err != nil {
			err = fmt.Errorf("recreating scenario %s (round %d): %w", scenario.Name(), round, err)
			_ = cleanupScenario(env, scenario)
			if ctx.Err() != nil {
				return nil //nolint:nilerr // shutting down
			}
			return err
		}

		for i := 0; i < opts.Iterations; i++ {
			if ctx.Err() != nil {
				break
			}
			if err := invokeAndVerify(ctx, env, scenario, opts.RunnerOpts); err != nil {
				err = fmt.Errorf("recreating scenario %s (round %d): %w", scenario.Name(), round, err)
				_ = cleanupScenario(env, scenario)
				if ctx.Err() != nil {
					return nil //nolint:nilerr // shutting down
				}
				return err
			}
		}

		if err := cleanupScenario(env, scenario); err != nil {
			err = fmt.Errorf("recreating scenario %s (round %d): %w", scenario.Name(), round, err)
			if ctx.Err() != nil {
				return nil //nolint:nilerr // shutting down
			}
			return err
		}
	}
}

// iterate is the stable scenario's iteration loop of one worker.
func iterate(ctx context.Context, env *Environment, scenario Scenario, opts RunnerOpts) error {
	interval := max(opts.IterationInterval, time.Second)
	for ctx.Err() == nil {
		if err := invokeAndVerify(ctx, env, scenario, opts); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
	return nil
}

// invokeAndVerify performs one invocation and its verification, updating the
// environment statistics. A missed event is either a hard error or a
// recorded miss, depending on TolerateMissedEvents. Failures caused by the
// activity phase ending (ctx done) are not failures: the runners treat them
// as a clean shutdown.
func invokeAndVerify(ctx context.Context, env *Environment, scenario Scenario, opts RunnerOpts) error {
	inv, err := scenario.Invoke(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil //nolint:nilerr // shutting down
		}
		return fmt.Errorf("scenario %s: invoke: %w", scenario.Name(), err)
	}
	if err := scenario.Verify(ctx, inv); err != nil {
		if ctx.Err() != nil {
			return nil //nolint:nilerr // shutting down
		}
		env.missed.Add(1)
		if opts.TolerateMissedEvents {
			env.Logf("WARNING: scenario %s missed event %s: %v", scenario.Name(), inv.Key, err)
			return nil
		}
		return fmt.Errorf("scenario %s: verify: %w", scenario.Name(), err)
	}
	env.delivered.Add(1)
	return nil
}

// cleanupScenario deletes the scenario and waits for its resources to be
// gone. It uses its own generous timeout so a cancelled activity phase
// cannot starve cleanup.
func cleanupScenario(env *Environment, scenario Scenario) error {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	if err := scenario.Delete(cleanupCtx); err != nil {
		return fmt.Errorf("scenario %s: delete: %w", scenario.Name(), err)
	}
	if err := scenario.WaitClean(cleanupCtx); err != nil {
		return fmt.Errorf("scenario %s: wait clean: %w", scenario.Name(), err)
	}
	return nil
}

// RunFailoverChaos repeatedly kills the pods of the
// objectbucket-notifications-adapter (the component that consumes Kafka
// notifications and dispatches them to the sinks) at random intervals until
// ctx is done.
func RunFailoverChaos(ctx context.Context, env *Environment) error {
	min, max := env.Config.FailoverMinInterval, env.Config.FailoverMaxInterval
	if max < min {
		max = min
	}

	var kills int
	defer func() {
		env.Logf("failover chaos: killed the adapter pods %d times", kills)
	}()

	for {
		interval := min + time.Duration(rand.Int64N(int64(max-min+1)))
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}

		out, err := utils.RunCmd("kubectl", "delete", "pod", "-n", env.Config.OperatorNamespace,
			"-l", "app.kubernetes.io/name=objectbucket-notifications-adapter", "--wait=false")
		if err != nil {
			// The deployment may be mid-rollout or already restarting; retry
			// on the next round.
			env.Logf("failover chaos: pod delete failed: %v: %s", err, out)
			continue
		}
		kills++
		env.Logf("failover chaos: deleted adapter pods: %s", strings.TrimSpace(out))
	}
}

// group is a minimal errgroup: it runs functions concurrently and collects
// their errors.
type group struct {
	wg   sync.WaitGroup
	mu   sync.Mutex
	errs []error
}

func (g *group) Go(fn func() error) {
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		if err := fn(); err != nil {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.errs = append(g.errs, err)
		}
	}()
}

func (g *group) Wait() []error {
	g.wg.Wait()
	return g.errs
}
