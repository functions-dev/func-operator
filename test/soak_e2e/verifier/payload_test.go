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

package main

import (
	"encoding/json"
	"testing"

	"github.com/functions-dev/func-operator/internal/objectbucketsource/eventmatch"
)

// TestNotificationPayloadMatchesAdapterExpectations pins the injected
// notification to what the adapter accepts and dispatches: the record must
// parse against the adapter's record header, the event name must match the
// subscription patterns ObjectBucketSource uses (real NooBaa event names
// carry no "s3:" prefix), and the bucket/object keys must round-trip.
func TestNotificationPayloadMatchesAdapterExpectations(t *testing.T) {
	payload := []byte(notificationPayload("my-bucket", "my/key.txt"))

	// The adapter's record header shape (see
	// internal/objectbucketsource/notificationserver/handler.go).
	var parsed struct {
		Records []struct {
			EventName string `json:"eventName"`
			S3        *struct {
				Bucket struct {
					Name string `json:"name"`
				} `json:"bucket"`
				Object struct {
					Key string `json:"key"`
				} `json:"object"`
			} `json:"s3"`
		} `json:"Records"`
	}
	if err := json.Unmarshal(payload, &parsed); err != nil {
		t.Fatalf("payload is not valid JSON: %v: %s", err, payload)
	}
	if len(parsed.Records) != 1 {
		t.Fatalf("payload has %d records, want 1: %s", len(parsed.Records), payload)
	}
	rec := parsed.Records[0]
	if rec.S3 == nil {
		t.Fatalf("record has no s3 field: %s", payload)
	}

	if rec.S3.Bucket.Name != "my-bucket" {
		t.Errorf("bucket = %q, want %q", rec.S3.Bucket.Name, "my-bucket")
	}
	if rec.S3.Object.Key != "my/key.txt" {
		t.Errorf("key = %q, want %q", rec.S3.Object.Key, "my/key.txt")
	}

	// The subscription pattern ObjectBucketSource scenarios use.
	if !eventmatch.MatchEvent("s3:ObjectCreated:*", rec.EventName) {
		t.Errorf("event name %q does not match the subscription pattern %q",
			rec.EventName, "s3:ObjectCreated:*")
	}

	// The harness's own key extraction must understand the payload too.
	if keys := extractKeys(payload); len(keys) != 1 || keys[0] != "my/key.txt" {
		t.Errorf("extractKeys(payload) = %v, want [my/key.txt]", keys)
	}
}
