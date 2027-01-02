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

// Command verifier is the in-cluster test harness of the soak/load/stress/
// failover e2e suites (see test/soak_e2e). It is deployed as a single pod in
// the test namespace and decouples the test suites (which run outside the
// cluster and cannot reach the Kafka bootstrap service directly) from the
// Kafka cluster:
//
//   - POST /record: records the S3 object keys contained in the posted
//     payload. The payload may be a single record (as posted by the sink
//     function of the function-sink scenarios), a raw S3 notification
//     {"Records": [...]}, or a CloudEvent envelope wrapping one.
//   - POST /subscribe?topic=X: adds a Kafka topic to the set of topics
//     consumed for verification. Only topics with the configured prefix are
//     accepted. Used by the kafka-sink scenarios before their first
//     invocation, so that no sink event can be missed.
//   - POST /inject?bucket=X&key=Y: injects a fake S3 notification for the
//     given bucket, replacing S3 uploads as the invocation step of the
//     scenarios. Depending on -delivery-mode it either produces into the
//     Kafka notifications topic consumed by the adapter (Kafka mode) or
//     POSTs directly to the adapter's HTTP notifications endpoint (HTTP
//     mode). In both cases the adapter dispatches the event exactly like a
//     real NooBaa notification.
//   - GET /check?key=X: reports whether the key has been recorded (either
//     via /record or via Kafka consumption).
//   - GET /stats: reports the number of recorded keys and subscribed topics.
//   - GET /healthz: liveness/readiness probe endpoint.
//
// The test suites reach it through an OpenShift Route (see
// framework.ExposeServiceRoute).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/IBM/sarama"

	kafkaconfig "github.com/functions-dev/func-operator/internal/objectbucketsource/kafka"
)

var (
	brokers       = flag.String("brokers", "my-cluster-kafka-bootstrap.kafka.svc:9095", "Kafka bootstrap servers")
	kafkaUser     = flag.String("kafka-user", "", "Kafka SASL user")
	kafkaPassword = flag.String("kafka-password", "", "Kafka SASL password")
	saslMechanism = flag.String("sasl-mechanism", "SCRAM-SHA-512",
		"Kafka SASL mechanism (PLAIN, SCRAM-SHA-256, SCRAM-SHA-512)")
	// notificationsTopic is the Kafka topic the adapter consumes; the harness
	// injects fake S3 notifications into it in kafka delivery mode.
	notificationsTopic = flag.String("notifications-topic", "mcg-adapter-notifications",
		"Kafka topic the adapter consumes (delivery mode kafka)")
	// deliveryMode selects how injected notifications reach the adapter:
	// "kafka" produces into notificationsTopic, "http" POSTs to adapterURL
	// (the adapter's notifications endpoint).
	deliveryMode = flag.String("delivery-mode", "kafka", "kafka or http")
	adapterURL   = flag.String("adapter-url", "", "adapter notifications endpoint (http mode)")
	// topicPrefix: only topics with this prefix may be subscribed for
	// verification.
	topicPrefix = flag.String("topic-prefix", "soak-", "allowed topic prefix for verification")
	addr        = flag.String("addr", ":8080", "HTTP listen address")
)

func main() {
	flag.Parse()

	store := newKeyStore()
	producer, err := newProducer()
	if err != nil {
		log.Fatalf("creating kafka producer: %v", err)
	}
	// Both the HTTP handlers (/record, /check) and the sink topic consumer
	// must share the same store: the scenarios verify kafka-sink deliveries
	// through /check.
	consumer, err := newSinkConsumer(store)
	if err != nil {
		log.Fatalf("creating kafka consumer: %v", err)
	}
	go consumer.janitor(context.Background())

	h := &harness{
		store:     store,
		producer:  producer,
		subscribe: consumer.subscribe,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /record", h.record)
	mux.HandleFunc("POST /subscribe", h.subscribeHandler)
	mux.HandleFunc("POST /inject", h.inject)
	mux.HandleFunc("GET /check", h.check)
	mux.HandleFunc("GET /stats", h.stats)

	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("soak harness listening on %s (brokers=%s notifications-topic=%s)",
		*addr, *brokers, *notificationsTopic)
	log.Fatal(srv.ListenAndServe())
}

// keyStore records the S3 object keys that reached a sink (directly via
// /record or via Kafka consumption of a sink topic).
type keyStore struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func newKeyStore() *keyStore {
	return &keyStore{seen: map[string]time.Time{}}
}

func (s *keyStore) add(key string) {
	if key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.seen[key]; !ok {
		s.seen[key] = time.Now()
		log.Printf("recorded key=%s (%d total)", key, len(s.seen))
	}
}

func (s *keyStore) has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.seen[key]
	return ok
}

func (s *keyStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.seen)
}

// harness wires the HTTP handlers to the key store, the Kafka producer and
// the Kafka subscriber.
type harness struct {
	store     *keyStore
	producer  sarama.SyncProducer
	subscribe func(topic string) error
}

func (h *harness) record(w http.ResponseWriter, r *http.Request) {
	body := make([]byte, 0, 4096)
	buf := make([]byte, 4096)
	for {
		n, err := r.Body.Read(buf)
		body = append(body, buf[:n]...)
		if err != nil {
			break
		}
		if len(body) > 1<<20 {
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
			return
		}
	}

	keys := extractKeys(body)
	if len(keys) == 0 {
		http.Error(w, fmt.Sprintf("no S3 keys found in payload: %.200s", body), http.StatusBadRequest)
		return
	}
	for _, key := range keys {
		h.store.add(key)
	}
	w.WriteHeader(http.StatusOK)
}

func (h *harness) subscribeHandler(w http.ResponseWriter, r *http.Request) {
	topic := r.URL.Query().Get("topic")
	if topic == "" || !strings.HasPrefix(topic, *topicPrefix) {
		http.Error(w, fmt.Sprintf("topic must be non-empty and have the %q prefix", *topicPrefix),
			http.StatusBadRequest)
		return
	}
	if err := h.subscribe(topic); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *harness) inject(w http.ResponseWriter, r *http.Request) {
	bucket := r.URL.Query().Get("bucket")
	key := r.URL.Query().Get("key")
	if bucket == "" || key == "" {
		http.Error(w, "bucket and key query parameters are required", http.StatusBadRequest)
		return
	}

	payload := notificationPayload(bucket, key)

	// The adapter processes the fake notification exactly like a real one:
	// both delivery paths end up in notificationHandler.processNotification.
	if strings.ToLower(*deliveryMode) == "http" {
		if *adapterURL == "" {
			http.Error(w, "delivery mode http requires -adapter-url", http.StatusInternalServerError)
			return
		}
		resp, err := http.Post(*adapterURL, "application/json", strings.NewReader(payload)) //nolint:gosec // test harness
		if err != nil {
			http.Error(w, fmt.Sprintf("posting notification to the adapter: %v", err), http.StatusInternalServerError)
			return
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			http.Error(w, fmt.Sprintf("adapter returned status %d: %s", resp.StatusCode, body), http.StatusInternalServerError)
			return
		}
		log.Printf("injected key=%s bucket=%s into adapter endpoint %s", key, bucket, *adapterURL)
		w.WriteHeader(http.StatusOK)
		return
	}

	msg := &sarama.ProducerMessage{
		Topic: *notificationsTopic,
		Key:   sarama.StringEncoder(bucket),
		Value: sarama.ByteEncoder(payload),
	}
	if _, _, err := h.producer.SendMessage(msg); err != nil {
		http.Error(w, fmt.Sprintf("sending kafka message: %v", err), http.StatusInternalServerError)
		return
	}
	log.Printf("injected key=%s bucket=%s into topic=%s", key, bucket, *notificationsTopic)
	w.WriteHeader(http.StatusOK)
}

func (h *harness) check(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	if key == "" {
		http.Error(w, "key query parameter is required", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"key":  key,
		"seen": h.store.has(key),
	})
}

func (h *harness) stats(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"keys": h.store.count(),
	})
}

// s3Record mirrors the fields of an S3 notification record the harness needs
// (the object key). It is used both for raw records and for records nested in
// a CloudEvent envelope.
type s3Record struct {
	Key       string `json:"key"`
	EventName string `json:"eventName"`
	S3        *struct {
		Bucket struct {
			Name string `json:"name"`
		} `json:"bucket"`
		Object struct {
			Key string `json:"key"`
		} `json:"object"`
	} `json:"s3"`
}

func (r s3Record) objectKey() string {
	if r.Key != "" {
		return r.Key
	}
	if r.S3 != nil {
		return r.S3.Object.Key
	}
	return ""
}

// extractKeys returns the S3 object keys contained in the given JSON payload.
// Supported shapes:
//   - a single record: {"key": "...", "s3": {"object": {"key": "..."}}} (as
//     posted by the sink function)
//   - a raw S3 notification: {"Records": [...]}
//   - a CloudEvent envelope wrapping the notification: {"data": {"Records":
//     [...]}} (as dispatched to kafka sink topics by the adapter)
func extractKeys(body []byte) []string {
	var envelope struct {
		Key     string          `json:"key"`
		Records []s3Record      `json:"Records"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil
	}

	records := envelope.Records
	if len(records) == 0 && envelope.Data != nil {
		var data struct {
			Records []s3Record `json:"Records"`
		}
		if err := json.Unmarshal(envelope.Data, &data); err == nil {
			records = data.Records
		}
	}

	keys := make([]string, 0, len(records)+1)
	if envelope.Key != "" {
		keys = append(keys, envelope.Key)
	}
	for _, rec := range records {
		if k := rec.objectKey(); k != "" {
			keys = append(keys, k)
		}
	}
	return keys
}

// newSaramaConfig builds the sarama configuration from the flags, reusing the
// operator's SASL/TLS wiring (internal/objectbucketsource/kafka).
func newSaramaConfig() (*sarama.Config, error) {
	secret := map[string][]byte{
		"protocol":       []byte("SASL_PLAINTEXT"),
		"user":           []byte(*kafkaUser),
		"password":       []byte(*kafkaPassword),
		"sasl.mechanism": []byte(*saslMechanism),
	}
	config, err := kafkaconfig.NewConfig(secret)
	if err != nil {
		return nil, err
	}
	config.Consumer.Offsets.Initial = sarama.OffsetNewest
	return config, nil
}

func newProducer() (sarama.SyncProducer, error) {
	config, err := newSaramaConfig()
	if err != nil {
		return nil, err
	}
	return sarama.NewSyncProducer(strings.Split(*brokers, ","), config)
}

// sinkConsumer verifies the sink topics with plain per-partition consumers
// (sarama.PartitionConsumer) instead of a consumer group: the subscribed
// topic set grows dynamically during a run (one topic per kafka-sink
// scenario instance), and a consumer group would have to rebalance (and
// restart at the newest offset) on every subscription change, silently
// losing events dispatched while the group is not yet stable. With partition
// consumers, subscribing a new topic starts new readers without disturbing
// the existing ones.
//
// Each partition reader starts at the newest offset. subscribe blocks until
// all partitions of the topic are being read, so scenarios may only start
// invoking after subscribe returned (an event produced before that would be
// behind the newest offset and never read).
type sinkConsumer struct {
	client  sarama.Client
	low     sarama.Consumer
	store   *keyStore
	mu      sync.Mutex
	readers map[string][]*partitionReader
}

type partitionReader struct {
	partition int32
	pc        sarama.PartitionConsumer
	done      chan struct{}
}

func newSinkConsumer(store *keyStore) (*sinkConsumer, error) {
	config, err := newSaramaConfig()
	if err != nil {
		return nil, err
	}
	client, err := sarama.NewClient(strings.Split(*brokers, ","), config)
	if err != nil {
		return nil, err
	}
	low, err := sarama.NewConsumerFromClient(client)
	if err != nil {
		return nil, err
	}
	return &sinkConsumer{
		client:  client,
		low:     low,
		store:   store,
		readers: map[string][]*partitionReader{},
	}, nil
}

// subscribe (re)starts the partition readers for the topic and blocks until
// all of its partitions are being read from the newest offset.
func (s *sinkConsumer) subscribe(topic string) error {
	// Refresh the metadata so a freshly created topic is visible.
	if err := s.client.RefreshMetadata(topic); err != nil {
		return fmt.Errorf("refreshing kafka metadata for topic %s: %w", topic, err)
	}
	partitions, err := s.client.Partitions(topic)
	if err != nil {
		return fmt.Errorf("getting partitions of topic %s: %w", topic, err)
	}
	if len(partitions) == 0 {
		return fmt.Errorf("topic %s has no partitions", topic)
	}

	// Replace any previous readers of the topic (e.g. a same-named topic
	// recreated by a scenario round).
	s.stopReaders(topic)

	readers := make([]*partitionReader, 0, len(partitions))
	for _, partition := range partitions {
		pc, err := s.low.ConsumePartition(topic, partition, sarama.OffsetNewest)
		if err != nil {
			for _, r := range readers {
				r.pc.AsyncClose()
			}
			return fmt.Errorf("consuming topic %s partition %d: %w", topic, partition, err)
		}
		r := &partitionReader{partition: partition, pc: pc, done: make(chan struct{})}
		readers = append(readers, r)
		go func() {
			defer close(r.done)
			for msg := range pc.Messages() {
				for _, key := range extractKeys(msg.Value) {
					s.store.add(key)
				}
			}
		}()
	}

	s.mu.Lock()
	s.readers[topic] = readers
	s.mu.Unlock()
	return nil
}

// stopReaders closes the partition readers of the given topic.
func (s *sinkConsumer) stopReaders(topic string) {
	s.mu.Lock()
	readers := s.readers[topic]
	delete(s.readers, topic)
	s.mu.Unlock()

	for _, r := range readers {
		r.pc.AsyncClose()
		<-r.done
	}
}

// janitor periodically drops the readers of topics that no longer exist (the
// scenarios delete their sink topics on cleanup; a reader would otherwise
// retry fetching a deleted topic forever).
func (s *sinkConsumer) janitor(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.mu.Lock()
			topics := make([]string, 0, len(s.readers))
			for t := range s.readers {
				topics = append(topics, t)
			}
			s.mu.Unlock()

			for _, topic := range topics {
				_ = s.client.RefreshMetadata(topic)
				if _, err := s.client.Partitions(topic); err != nil {
					log.Printf("stopping readers of topic %s: %v", topic, err)
					s.stopReaders(topic)
				}
			}
		}
	}
}

// nowRFC3339 returns the current time in the format NooBaa uses for
// eventTime.
func nowRFC3339() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

// notificationPayload builds a fake S3 notification for the given bucket and
// key. The record mirrors a real NooBaa S3 notification (see the Records
// entries NooBaa produces for its kafka connection): notably the event name
// carries no "s3:" prefix, which is what the adapter's event matching
// expects (eventmatch.MatchEvent strips the prefix from the subscription
// pattern only).
func notificationPayload(bucket, key string) string {
	const recordFormat = `{"Records":[{"eventVersion":"2.3","eventSource":"noobaa:s3",` +
		`"eventTime":%q,"eventName":"ObjectCreated:Put",` +
		`"s3":{"s3SchemaVersion":"1.0","bucket":{"name":%q,"arn":"arn:aws:s3:::%s"},` +
		`"object":{"key":%q,"sequencer":1,"size":1}}}]}`
	return fmt.Sprintf(recordFormat, nowRFC3339(), bucket, bucket, key)
}
