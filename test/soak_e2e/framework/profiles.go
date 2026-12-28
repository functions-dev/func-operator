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
	"time"
)

// The profiles compose the scenario runners into the four suites. Each
// profile bounds its activity phase with the configured Duration; creation
// and cleanup happen before/after it.

// RunSoakProfile runs the soak composition: stable scenarios that are created
// just once and iterated for the whole duration, plus same-named and
// unique-named recreating scenarios with a limited number of iterations per
// creation.
func RunSoakProfile(ctx context.Context, env *Environment) error {
	return runProfile(ctx, env, soakComposition)
}

// RunLoadProfile runs the load composition: the same scenarios as the soak
// profile, but with more instances of each, and multiple parallel invocations
// per scenario.
func RunLoadProfile(ctx context.Context, env *Environment) error {
	return runProfile(ctx, env, loadComposition)
}

// RunStressProfile runs the stress composition: like load, but every
// StressStep it increases the number of stable scenario instances until
// StressMaxInstances is reached.
func RunStressProfile(ctx context.Context, env *Environment) error {
	return runProfile(ctx, env, stressComposition)
}

// RunFailoverProfile runs the load composition with an additional failover
// process that randomly kills the objectbucket-notifications-adapter pods.
// Missed events are tolerated up to MaxMissedEventRatio (a pod kill
// mid-processing can legitimately lose an event), the ratio is asserted at
// the end.
func RunFailoverProfile(ctx context.Context, env *Environment) error {
	return runProfile(ctx, env, func(ctx context.Context, env *Environment, g *group) {
		loadComposition(ctx, env, g)
		g.Go(func() error {
			return RunFailoverChaos(ctx, env)
		})
	})
}

// composition starts the scenario runners of a profile into the given group,
// bounded by the given (already deadline-limited) context.
type composition func(ctx context.Context, env *Environment, g *group)

// runProfile runs a composition under a Duration-bounded context, waits for
// it to finish (including cleanup) and asserts the final event statistics.
func runProfile(ctx context.Context, env *Environment, c composition) error {
	env.Logf("starting profile: duration=%s iteration-interval=%s parallel-invocations=%d recreate-iterations=%d",
		env.Config.Duration, env.Config.IterationInterval,
		env.Config.ParallelInvocations, env.Config.RecreateIterations)

	actx, cancel := context.WithTimeout(ctx, env.Config.Duration)
	defer cancel()

	start := time.Now()
	g := &group{}
	g.Go(func() error {
		return logProgress(actx, env, start)
	})
	c(actx, env, g)
	errs := g.Wait()

	delivered, missed := env.Stats()
	env.Logf("profile finished in %s: %d events delivered, %d missed",
		time.Since(start).Round(time.Second), delivered, missed)

	return finalize(env, errs)
}

// logProgress logs the event statistics once a minute so long runs can be
// monitored.
func logProgress(ctx context.Context, env *Environment, start time.Time) error {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			delivered, missed := env.Stats()
			env.Logf("progress after %s: %d events delivered, %d missed",
				time.Since(start).Round(time.Second), delivered, missed)
		}
	}
}

// soakComposition: one stable instance per scenario kind, plus one
// same-named and one unique-named recreating instance per kind.
func soakComposition(ctx context.Context, env *Environment, g *group) {
	g.Go(func() error {
		return RunStable(ctx, env, NewFunctionSinkFactory(), "")
	})
	g.Go(func() error {
		return RunStable(ctx, env, NewKafkaSinkFactory(), "")
	})
	g.Go(func() error {
		return RunRecreate(ctx, env, NewFunctionSinkFactory(), env.recreateOpts(false))
	})
	g.Go(func() error {
		return RunRecreate(ctx, env, NewKafkaSinkFactory(), env.recreateOpts(false))
	})
	g.Go(func() error {
		return RunRecreate(ctx, env, NewFunctionSinkFactory(), env.recreateOpts(true))
	})
	g.Go(func() error {
		return RunRecreate(ctx, env, NewKafkaSinkFactory(), env.recreateOpts(true))
	})
}

// loadComposition: LoadInstances stable instances per scenario kind (each
// with parallel invocations), plus the soak profile's recreating scenarios.
func loadComposition(ctx context.Context, env *Environment, g *group) {
	for i := 0; i < env.Config.LoadInstances; i++ {
		suffix := fmt.Sprintf("-%d", i)
		g.Go(func() error {
			return RunStable(ctx, env, NewFunctionSinkFactory(), suffix)
		})
		g.Go(func() error {
			return RunStable(ctx, env, NewKafkaSinkFactory(), suffix)
		})
	}
	soakComposition(ctx, env, g)
}

// stressComposition: starts with a small load composition and adds
// StressStepInstances more stable scenarios every StressStep, alternating
// between the scenario kinds, until StressMaxInstances is reached.
func stressComposition(ctx context.Context, env *Environment, g *group) {
	instances := 0

	// Start small: two stable instances (one per kind).
	startInstances := 2
	for i := 0; i < startInstances; i++ {
		suffix := fmt.Sprintf("-%d", i)
		kind := NewFunctionSinkFactory()
		if i%2 == 1 {
			kind = NewKafkaSinkFactory()
		}
		g.Go(func() error {
			return RunStable(ctx, env, kind, suffix)
		})
		instances++
	}

	// Increase over time.
	g.Go(func() error {
		ticker := time.NewTicker(env.Config.StressStep)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				for i := 0; i < env.Config.StressStepInstances && instances < env.Config.StressMaxInstances; i++ {
					suffix := fmt.Sprintf("-%d", instances)
					kind := NewFunctionSinkFactory()
					if instances%2 == 1 {
						kind = NewKafkaSinkFactory()
					}
					g.Go(func() error {
						return RunStable(ctx, env, kind, suffix)
					})
					instances++
				}
				env.Logf("stress: %d scenario instances running", instances)
				if instances >= env.Config.StressMaxInstances {
					return nil
				}
			}
		}
	})
}

// recreateOpts assembles the recreating runner options from the config.
func (env *Environment) recreateOpts(uniqueName bool) RecreateOpts {
	return RecreateOpts{
		RunnerOpts: env.runnerOpts(),
		Iterations: env.Config.RecreateIterations,
		UniqueName: uniqueName,
	}
}

// finalize asserts the final event statistics and joins the collected
// errors.
func finalize(env *Environment, errs []error) error {
	delivered, missed := env.Stats()

	if env.Config.TolerateMissedEvents {
		total := delivered + missed
		if total == 0 {
			errs = append(errs, errors.New("no events were verified at all"))
		} else if ratio := float64(missed) / float64(total); ratio > env.Config.MaxMissedEventRatio {
			errs = append(errs, fmt.Errorf(
				"missed %d of %d events (%.1f%%), more than the tolerated %.1f%%",
				missed, total, ratio*100, env.Config.MaxMissedEventRatio*100))
		}
	}

	return errors.Join(errs...)
}
