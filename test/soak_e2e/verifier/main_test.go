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
	"reflect"
	"testing"
)

func TestExtractKeys(t *testing.T) {
	testCases := []struct {
		name     string
		payload  string
		expected []string
	}{
		{
			name:     "invalid JSON",
			payload:  "not json",
			expected: nil,
		},
		{
			name:     "a single record posted by the sink function",
			payload:  `{"key": "a/b/c.txt", "bucket": "bkt", "event": "s3:ObjectCreated:Put"}`,
			expected: []string{"a/b/c.txt"},
		},
		{
			name: "a raw S3 notification",
			payload: `{"Records":[
				{"eventName":"s3:ObjectCreated:Put","s3":{"bucket":{"name":"bkt"},"object":{"key":"k1"}}},
				{"eventName":"s3:ObjectCreated:Put","s3":{"bucket":{"name":"bkt"},"object":{"key":"k2"}}}
			]}`,
			expected: []string{"k1", "k2"},
		},
		{
			name: "a CloudEvent envelope wrapping the notification (kafka sink)",
			payload: `{"specversion":"1.0","type":"com.noobaa.s3.notification",
				"data":{"Records":[
					{"eventName":"s3:ObjectCreated:Put","s3":{"bucket":{"name":"bkt"},"object":{"key":"k3"}}}
				]}}`,
			expected: []string{"k3"},
		},
		{
			name:     "records without object keys are ignored",
			payload:  `{"Records":[{"eventName":"s3:ObjectCreated:Put","s3":{"bucket":{"name":"bkt"}}}]}`,
			expected: []string{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			keys := extractKeys([]byte(tc.payload))
			if !reflect.DeepEqual(keys, tc.expected) {
				t.Errorf("extractKeys(%s) = %v, want %v", tc.payload, keys, tc.expected)
			}
		})
	}
}
