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
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sourcesv1alpha1 "github.com/functions-dev/func-operator/api/sources/v1alpha1"
)

// Scenario is the building block of the soak/load/stress/failover suites.
// Its lifecycle has the five steps every scenario is composed of:
//
//  1. Create      - creates the scenario's resources
//  2. WaitReady   - waits/checks until the scenario is ready to deliver
//  3. Iterate      - Invoke (send an event into the pipeline) + Verify
//     (assert the event reached the sink); safe for concurrent use, so
//     multiple iterations can run in parallel
//  4. Delete      - deletes the scenario's resources
//  5. WaitClean   - waits/checks until the resources are gone (so a
//     same-named scenario can be created again)
//
// The runners in runner.go combine these steps into stable (created once,
// iterated until the test ends) and recreating (create -> iterate N times ->
// delete -> clean, repeated) executions, either with a fixed name or with a
// unique name per creation.
type Scenario interface {
	// Name returns the scenario instance name (unique per creation).
	Name() string
	Create(ctx context.Context) error
	WaitReady(ctx context.Context) error
	Invoke(ctx context.Context) (*Invocation, error)
	Verify(ctx context.Context, inv *Invocation) error
	Delete(ctx context.Context) error
	WaitClean(ctx context.Context) error
}

// Invocation is a single invocation of a scenario: the fake S3 event that was
// injected, identified by its (suite-wide unique) object key.
type Invocation struct {
	// Key is the S3 object key of the injected event.
	Key string
	// Bucket is the bucket the event was injected for.
	Bucket string
}

// ScenarioFactory creates scenario instances. The same factory can be used
// for multiple concurrent instances; instanceName is the full, unique name
// of the instance (derived from the factory name by the runners).
type ScenarioFactory interface {
	Name() string
	NewScenario(env *Environment, instanceName string) Scenario
}

// Environment holds the shared test infrastructure of a suite run: the k8s
// client, the test namespace, the configuration and the harness connection.
// It is also the sink of the event statistics (delivered/missed).
type Environment struct {
	Config    *Config
	Client    client.Client
	Namespace string

	// stats counts invocation outcomes across all scenarios.
	delivered atomic.Int64
	missed    atomic.Int64
}

// Stats returns the number of delivered and missed events so far.
func (e *Environment) Stats() (delivered, missed int64) {
	return e.delivered.Load(), e.missed.Load()
}

// sinkKind distinguishes the two ObjectBucketSource scenario flavors.
type sinkKind string

const (
	sinkKindFunction sinkKind = "fn"
	sinkKindKafka    sinkKind = "kafka"
)

// objectBucketSourceScenario is a scenario based on an ObjectBucketSource
// backed by a real ObjectBucketClaim, with either the suite's sink function
// (HTTP) or a per-instance Kafka topic as the sink.
//
// Invocation does not upload into the bucket: it asks the harness to inject a
// fake S3 notification into the Kafka notifications topic the
// objectbucket-notifications-adapter consumes, which the adapter dispatches
// exactly like a real NooBaa notification. Verification asks the harness
// whether the injected object key reached the sink (directly from the sink
// function, or through the harness's Kafka consumer for kafka sinks).
type objectBucketSourceScenario struct {
	env  *Environment
	kind sinkKind
	name string

	obcName    string
	bucketName string
	sourceName string
	// sinkTopic is the Kafka topic used as sink (kafka kind only).
	sinkTopic string

	seq atomic.Int64
}

// NewFunctionSinkFactory returns the factory of the "ObjectBucketSource with
// a function as a sink" scenario: the source's sink is the suite's shared
// sink function, which forwards received events to the harness.
func NewFunctionSinkFactory() ScenarioFactory {
	return &obsFactory{kind: sinkKindFunction, name: "obs-fn-sink"}
}

// NewKafkaSinkFactory returns the factory of the "ObjectBucketSource with a
// kafka topic as a sink" scenario: each scenario instance creates its own
// Kafka topic and the source's sink is "kafka:<topic>". The harness consumes
// the topic and records the delivered object keys.
func NewKafkaSinkFactory() ScenarioFactory {
	return &obsFactory{kind: sinkKindKafka, name: "obs-kafka-sink"}
}

type obsFactory struct {
	kind sinkKind
	name string
}

func (f *obsFactory) Name() string { return f.name }

func (f *obsFactory) NewScenario(env *Environment, instanceName string) Scenario {
	return &objectBucketSourceScenario{
		env:  env,
		kind: f.kind,
		name: instanceName,
	}
}

func (s *objectBucketSourceScenario) Name() string { return s.name }

func (s *objectBucketSourceScenario) Create(ctx context.Context) error {
	env := s.env
	s.obcName = s.name + "-bucket"

	if s.kind == sinkKindKafka {
		// Kafka topic names are limited to [a-zA-Z0-9._-]; the instance name
		// already contains only those characters.
		s.sinkTopic = "soak-sink-" + strings.ToLower(s.name)
		if len(s.sinkTopic) > 200 {
			s.sinkTopic = "soak-sink-" + strings.ToLower(rand.String(20))
		}
		if err := createKafkaTopic(env.Config, s.sinkTopic); err != nil {
			return err
		}
		if err := waitForKafkaTopicReady(env.Config, s.sinkTopic); err != nil {
			return err
		}
	}

	if err := createObjectBucketClaim(env.Namespace, s.obcName); err != nil {
		return err
	}
	if err := waitForObjectBucketClaim(env.Namespace, s.obcName); err != nil {
		return err
	}
	bucketName, err := bucketNameForClaim(env.Namespace, s.obcName)
	if err != nil {
		return err
	}
	s.bucketName = bucketName

	sinkURI := sinkFunctionURI(env.Namespace)
	if s.kind == sinkKindKafka {
		sinkURI = "kafka:" + s.sinkTopic
	}

	s.sourceName = s.name
	source := &sourcesv1alpha1.ObjectBucketSource{
		ObjectMeta: metav1.ObjectMeta{
			Name:      s.sourceName,
			Namespace: env.Namespace,
		},
		Spec: sourcesv1alpha1.ObjectBucketSourceSpec{
			ObjectBucketClaim: sourcesv1alpha1.OBCReference{
				Name: s.obcName,
			},
			Events: []string{"s3:ObjectCreated:*"},
			Sink: sourcesv1alpha1.SinkSpec{
				URI: sinkURI,
			},
		},
	}
	if err := env.Client.Create(ctx, source); err != nil {
		return fmt.Errorf("creating ObjectBucketSource %s: %w", s.sourceName, err)
	}
	return nil
}

func (s *objectBucketSourceScenario) WaitReady(ctx context.Context) error {
	// Subscribe the harness to the sink topic before the first invocation,
	// so no delivered event can be missed.
	if s.kind == sinkKindKafka {
		if err := harnessSubscribe(s.sinkTopic); err != nil {
			return err
		}
	}

	env := s.env
	for _, cond := range []string{
		sourcesv1alpha1.ConditionOBCCredentialsAvailable,
		sourcesv1alpha1.ConditionBucketNotificationSet,
		sourcesv1alpha1.ConditionTestEventReceived,
	} {
		if err := wait.PollUntilContextTimeout(ctx, 2*time.Second, 10*time.Minute, false,
			func(ctx context.Context) (bool, error) {
				return objectBucketSourceCondition(ctx, env.Client,
					env.Namespace, s.sourceName, cond)
			}); err != nil {
			return fmt.Errorf("waiting for condition %s of ObjectBucketSource %s: %w",
				cond, s.sourceName, err)
		}
	}
	return nil
}

func (s *objectBucketSourceScenario) Invoke(ctx context.Context) (*Invocation, error) {
	key := fmt.Sprintf("%s/%06d/%s", s.name, s.seq.Add(1), rand.String(6))
	if err := harnessInject(ctx, s.bucketName, key); err != nil {
		return nil, err
	}
	return &Invocation{Key: key, Bucket: s.bucketName}, nil
}

func (s *objectBucketSourceScenario) Verify(ctx context.Context, inv *Invocation) error {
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

func (s *objectBucketSourceScenario) Delete(ctx context.Context) error {
	env := s.env

	source := &sourcesv1alpha1.ObjectBucketSource{
		ObjectMeta: metav1.ObjectMeta{Name: s.sourceName, Namespace: env.Namespace},
	}
	if err := env.Client.Delete(ctx, source, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil {
		return fmt.Errorf("deleting ObjectBucketSource %s: %w", s.sourceName,
			client.IgnoreNotFound(err))
	}

	if _, err := deleteKubectl("objectbucketclaim", s.obcName, env.Namespace); err != nil {
		return fmt.Errorf("deleting ObjectBucketClaim %s/%s: %w", env.Namespace, s.obcName, err)
	}

	if s.kind == sinkKindKafka {
		if err := deleteKafkaTopic(env.Config, s.sinkTopic); err != nil {
			return err
		}
	}
	return nil
}

func (s *objectBucketSourceScenario) WaitClean(ctx context.Context) error {
	env := s.env

	// All resources must be really gone before a same-named recreation.
	checks := []func() (bool, error){
		func() (bool, error) {
			return kubectlGetExists("objectbucketsource", s.sourceName, env.Namespace)
		},
		func() (bool, error) {
			return objectBucketClaimExists(env.Namespace, s.obcName)
		},
		func() (bool, error) {
			return kubectlGetExists("configmap", s.obcName, env.Namespace)
		},
		func() (bool, error) {
			return kubectlGetExists("secret", s.obcName, env.Namespace)
		},
	}
	if s.kind == sinkKindKafka {
		checks = append(checks, func() (bool, error) {
			return kafkaTopicExists(env.Config, s.sinkTopic)
		})
	}

	return wait.PollUntilContextTimeout(ctx, 2*time.Second, 10*time.Minute, false,
		func(ctx context.Context) (bool, error) {
			for _, check := range checks {
				exists, err := check()
				if err != nil {
					return false, err
				}
				if exists {
					return false, nil
				}
			}
			return true, nil
		})
}

// objectBucketSourceCondition reports whether the ObjectBucketSource has the
// given condition set to True.
func objectBucketSourceCondition(ctx context.Context, c client.Client,
	namespace, name, conditionType string) (bool, error) {
	source := &sourcesv1alpha1.ObjectBucketSource{}
	if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, source); err != nil {
		return false, nil //nolint:nilerr // retry on transient errors
	}
	cond := meta.FindStatusCondition(source.Status.Conditions, conditionType)
	if cond == nil {
		return false, nil
	}
	if cond.Status != metav1.ConditionTrue {
		return false, nil
	}
	return true, nil
}
