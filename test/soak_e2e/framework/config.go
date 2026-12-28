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

// Package framework implements the scenario abstraction and the shared
// infrastructure of the soak/load/stress/failover e2e suites (see
// test/soak_e2e/*/). The suites themselves are thin Ginkgo wrappers around
// the profiles defined in profiles.go.
package framework

import (
	"os"
	"strconv"
	"time"
)

// Config holds the profile configuration of a suite run. Every field has a
// default that can be overridden through the SOAK_* environment variables, so
// the same suite binaries can be re-tuned without a rebuild.
type Config struct {
	// Duration is how long the scenario activity phase runs (creation and
	// cleanup happen before/after it).
	Duration time.Duration

	// IterationInterval is the pause between successive invocations of one
	// iteration worker.
	IterationInterval time.Duration

	// VerifyTimeout is how long a scenario waits for an invoked event to be
	// observed at the sink before considering it missed.
	VerifyTimeout time.Duration

	// RecreateIterations is how many invoke/verify iterations each creation
	// of a recreating scenario performs before being deleted again.
	RecreateIterations int

	// LoadInstances is how many instances of each scenario kind the load and
	// failover profiles create.
	LoadInstances int

	// ParallelInvocations is how many invoke/verify workers run in parallel
	// per stable scenario instance.
	ParallelInvocations int

	// StressStep is how often the stress profile adds more scenarios.
	StressStep time.Duration

	// StressStepInstances is how many scenario instances the stress profile
	// adds per step.
	StressStepInstances int

	// StressMaxInstances is the total number of scenario instances the
	// stress profile never exceeds.
	StressMaxInstances int

	// FailoverMinInterval and FailoverMaxInterval delimit the random interval
	// between two failover pod deletions.
	FailoverMinInterval time.Duration
	FailoverMaxInterval time.Duration

	// TolerateMissedEvents makes the runners treat verification timeouts as
	// warnings instead of failures (used by the failover profile, where a pod
	// kill mid-processing can legitimately lose an event). The final
	// miss ratio is still asserted (MaxMissedEventRatio).
	TolerateMissedEvents bool

	// MaxMissedEventRatio is the maximum fraction of missed events the
	// failover profile tolerates (0.2 = 20%).
	MaxMissedEventRatio float64

	// OperatorNamespace is the namespace the objectbucket-notifications-adapter
	// (and the func-operator) run in.
	OperatorNamespace string

	// KafkaNamespace, KafkaCluster and KafkaBootstrapServers describe the
	// Strimzi Kafka cluster: where the KafkaTopics/KafkaUsers are created and
	// how the in-cluster harness reaches Kafka.
	KafkaNamespace       string
	KafkaCluster         string
	KafkaBootstrapServer string

	// NotificationsTopic is the Kafka topic the adapter consumes, and where
	// the harness injects fake S3 notifications in Kafka delivery mode.
	NotificationsTopic string

	// AdapterDeliveryMode is how the harness reaches the adapter with fake
	// notifications: "kafka" (produce into NotificationsTopic) or "http"
	// (POST to AdapterURL). It is detected from the adapter deployment's
	// NOTIFICATIONS_MODE env at setup.
	AdapterDeliveryMode string
	// AdapterURL is the adapter notifications endpoint used in http delivery
	// mode.
	AdapterURL string

	// SkipCleanup leaves all test resources in place after the suite (for
	// debugging).
	SkipCleanup bool
}

// ConfigFromEnv loads the configuration from the environment, using the given
// values as defaults.
func ConfigFromEnv(defaults Config) *Config {
	cfg := defaults
	applyTimingOverrides(&cfg)
	applyLoadOverrides(&cfg)
	applyFailoverOverrides(&cfg)
	applyClusterOverrides(&cfg)
	return &cfg
}

// applyTimingOverrides loads the duration/iteration knobs.
func applyTimingOverrides(cfg *Config) {
	if v := envDuration("SOAK_DURATION"); v > 0 {
		cfg.Duration = v
	}
	if v := envDuration("SOAK_ITERATION_INTERVAL"); v > 0 {
		cfg.IterationInterval = v
	}
	if v := envDuration("SOAK_VERIFY_TIMEOUT"); v > 0 {
		cfg.VerifyTimeout = v
	}
	if v := envInt("SOAK_RECREATE_ITERATIONS"); v > 0 {
		cfg.RecreateIterations = v
	}
}

// applyLoadOverrides loads the load/stress sizing knobs.
func applyLoadOverrides(cfg *Config) {
	if v := envInt("SOAK_LOAD_INSTANCES"); v > 0 {
		cfg.LoadInstances = v
	}
	if v := envInt("SOAK_PARALLEL_INVOCATIONS"); v > 0 {
		cfg.ParallelInvocations = v
	}
	if v := envDuration("SOAK_STRESS_STEP"); v > 0 {
		cfg.StressStep = v
	}
	if v := envInt("SOAK_STRESS_STEP_INSTANCES"); v > 0 {
		cfg.StressStepInstances = v
	}
	if v := envInt("SOAK_STRESS_MAX_INSTANCES"); v > 0 {
		cfg.StressMaxInstances = v
	}
}

// applyFailoverOverrides loads the chaos/tolerance knobs.
func applyFailoverOverrides(cfg *Config) {
	if v := envDuration("SOAK_FAILOVER_MIN_INTERVAL"); v > 0 {
		cfg.FailoverMinInterval = v
	}
	if v := envDuration("SOAK_FAILOVER_MAX_INTERVAL"); v > 0 {
		cfg.FailoverMaxInterval = v
	}
	if v, ok := os.LookupEnv("SOAK_TOLERATE_MISSED_EVENTS"); ok {
		cfg.TolerateMissedEvents = v == "true" || v == "1"
	}
	if v := envString("SOAK_MAX_MISSED_RATIO"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			cfg.MaxMissedEventRatio = f
		}
	}
}

// applyClusterOverrides loads the cluster/infrastructure location knobs.
func applyClusterOverrides(cfg *Config) {
	if v := envString("E2E_OPERATOR_NAMESPACE"); v != "" {
		cfg.OperatorNamespace = v
	}
	if v := envString("SOAK_KAFKA_NAMESPACE"); v != "" {
		cfg.KafkaNamespace = v
	}
	if v := envString("SOAK_KAFKA_CLUSTER"); v != "" {
		cfg.KafkaCluster = v
	}
	if v := envString("SOAK_KAFKA_BOOTSTRAP"); v != "" {
		cfg.KafkaBootstrapServer = v
	}
	if v := envString("SOAK_NOTIFICATIONS_TOPIC"); v != "" {
		cfg.NotificationsTopic = v
	}
	if v, ok := os.LookupEnv("SOAK_SKIP_CLEANUP"); ok {
		cfg.SkipCleanup = v == "true" || v == "1"
	}
}

func envString(name string) string {
	return os.Getenv(name)
}

func envDuration(name string) time.Duration {
	v := os.Getenv(name)
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0
	}
	return d
}

func envInt(name string) int {
	v := os.Getenv(name)
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0
	}
	return n
}
