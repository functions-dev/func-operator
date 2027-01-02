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
	"fmt"
	"log"
	"time"

	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sourcesv1alpha1 "github.com/functions-dev/func-operator/api/sources/v1alpha1"
)

// Suite holds the shared state of one suite run (one of soak/load/stress/
// failover): the environment and the resources to clean up on teardown.
type Suite struct {
	Env       *Environment
	Namespace string
}

// SuiteDefaults carries the per-suite default configuration into
// SetupSuite; the SOAK_* environment variables override every field.
type SuiteDefaults struct {
	// Duration is the default activity phase duration.
	Duration time.Duration
	// TolerateMissedEvents defaults (failover: true, others: false).
	TolerateMissedEvents bool
}

// SetupSuite sets up the shared infrastructure of a suite run:
//
//   - a Kubernetes client (against the cluster the current kubeconfig points
//     at; see test/soak_e2e/README.md for the cluster prerequisites)
//   - a function image registry (REGISTRY when set, the OpenShift integrated
//     registry otherwise)
//   - a random test namespace with a registry pull secret
//   - the harness KafkaUser (verify soak- topics, inject into the
//     notifications topic)
//   - the in-cluster harness deployment (see test/soak_e2e/verifier), exposed
//     via an OpenShift Route
//   - the shared sink function of the function-sink scenarios
//
// When a setup step fails, the resources created so far are cleaned up.
func SetupSuite(defaults SuiteDefaults) (*Suite, error) {
	log.SetFlags(log.Ltime)

	cfg := ConfigFromEnv(Config{
		Duration:             defaults.Duration,
		IterationInterval:    10 * time.Second,
		VerifyTimeout:        2 * time.Minute,
		RecreateIterations:   3,
		LoadInstances:        10,
		ParallelInvocations:  3,
		StressStep:           10 * time.Minute,
		StressStepInstances:  2,
		StressMaxInstances:   50,
		FailoverMinInterval:  time.Minute,
		FailoverMaxInterval:  5 * time.Minute,
		MaxMissedEventRatio:  0.2,
		TolerateMissedEvents: defaults.TolerateMissedEvents,
		OperatorNamespace:    "func-operator-system",
		KafkaNamespace:       "kafka",
		KafkaCluster:         "my-cluster",
		KafkaBootstrapServer: "my-cluster-kafka-bootstrap.kafka.svc:9095",
		NotificationsTopic:   "mcg-adapter-notifications",
	})

	// failed tracks the resources created so far, so that a failing setup
	// step does not leave them behind.
	var namespace, kafkaUser string
	cleanup := func() {
		if cfg.SkipCleanup {
			return
		}
		if namespace != "" {
			_ = deleteNamespace(namespace)
		}
		if kafkaUser != "" {
			_ = deleteKafkaUser(cfg, kafkaUser)
		}
	}

	fail := func(err error) (*Suite, error) {
		cleanup()
		return nil, err
	}

	if err := sourcesv1alpha1.AddToScheme(scheme.Scheme); err != nil {
		return fail(fmt.Errorf("registering the sources scheme: %w", err))
	}

	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	kubeConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		loadingRules, &clientcmd.ConfigOverrides{})
	restConfig, err := kubeConfig.ClientConfig()
	if err != nil {
		return fail(fmt.Errorf("loading kubeconfig: %w", err))
	}
	k8sClient, err := client.New(restConfig, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		return fail(fmt.Errorf("creating kubernetes client: %w", err))
	}

	// How the harness must deliver fake notifications depends on the adapter
	// mode: in Kafka mode it produces into the notifications topic, in HTTP
	// mode it POSTs to the adapter notifications endpoint.
	cfg.AdapterDeliveryMode, cfg.AdapterURL, err = detectAdapterDeliveryMode(k8sClient, cfg.OperatorNamespace)
	if err != nil {
		return fail(err)
	}
	log.Printf("adapter delivery mode: %s (endpoint %q)", cfg.AdapterDeliveryMode, cfg.AdapterURL)

	if err := setupFunctionRegistry(); err != nil {
		return fail(err)
	}

	namespace, err = createNamespace()
	if err != nil {
		return fail(err)
	}
	if err := createRegistryPullSecret(namespace); err != nil {
		return fail(err)
	}

	env := &Environment{
		Config:    cfg,
		Client:    k8sClient,
		Namespace: namespace,
	}

	// The harness KafkaUser must exist before the harness deployment (its
	// credentials are mounted from the user's secret).
	harnessKafkaUser, err = createHarnessKafkaUser(cfg)
	kafkaUser = harnessKafkaUser
	if err != nil {
		return fail(err)
	}
	if err := waitForKafkaUserReady(cfg, harnessKafkaUser); err != nil {
		return fail(err)
	}

	if _, err := deployHarness(cfg, namespace); err != nil {
		return fail(err)
	}

	if err := deploySinkFunction(namespace); err != nil {
		return fail(err)
	}

	env.Logf("suite set up: namespace=%s harness=%s operator-namespace=%s",
		namespace, harnessURL, cfg.OperatorNamespace)
	return &Suite{Env: env, Namespace: namespace}, nil
}

// Teardown cleans up the suite's resources: the test namespace (which
// removes the harness, the sink function and all scenario resources) and the
// KafkaTopics/KafkaUser created in the Kafka namespace. Nothing is deleted
// when SOAK_SKIP_CLEANUP=true. It is a no-op when setup failed (AfterSuite
// runs even after a failed BeforeSuite).
func (s *Suite) Teardown() {
	if s == nil {
		return
	}
	if s.Env.Config.SkipCleanup {
		s.Env.Logf("skipping cleanup (SOAK_SKIP_CLEANUP=true)")
		return
	}

	if err := deleteNamespace(s.Namespace); err != nil {
		s.Env.Logf("teardown: %v", err)
	}

	// Scenario WaitClean removes the sink topics; this is the safety net for
	// failed runs.
	if err := deleteKafkaTopicsByLabel(s.Env.Config); err != nil {
		s.Env.Logf("teardown: %v", err)
	}

	if err := deleteKafkaUser(s.Env.Config, harnessKafkaUser); err != nil {
		s.Env.Logf("teardown: %v", err)
	}
}

// Logf writes a timestamped log line. The suites run under Ginkgo, so the
// lines end up in the Ginkgo output.
func (e *Environment) Logf(format string, args ...any) {
	log.Printf(format, args...)
}
