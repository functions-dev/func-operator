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
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestHarnessManifest renders the harness manifest for both adapter delivery
// modes and validates it: every %x! format placeholder must be filled, the
// result must be valid YAML, and the mode-specific flags must be present.
func TestHarnessManifest(t *testing.T) {
	for _, tc := range []struct {
		mode       string
		adapterURL string
	}{
		{mode: "kafka"},
		{
			mode: "http",
			adapterURL: "http://objectbucket-notifications-adapter-notifications." +
				"func-operator-system.svc.cluster.local:8888/",
		},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			cfg := &Config{
				KafkaBootstrapServer: "my-cluster-kafka-bootstrap.kafka.svc:9095",
				NotificationsTopic:   "mcg-adapter-notifications",
				AdapterDeliveryMode:  tc.mode,
				AdapterURL:           tc.adapterURL,
			}

			manifest := harnessManifest(cfg, "test-ns", "registry/soak-harness:test")

			if strings.Contains(manifest, "%!") {
				t.Errorf("manifest contains unfilled format placeholders:\n%s", manifest)
			}
			if !strings.Contains(manifest, "-delivery-mode="+tc.mode) {
				t.Errorf("manifest is missing the -delivery-mode=%s arg:\n%s", tc.mode, manifest)
			}
			if tc.mode == "http" && !strings.Contains(manifest, "-adapter-url="+tc.adapterURL) {
				t.Errorf("manifest is missing the -adapter-url arg:\n%s", manifest)
			}
			if tc.mode == "kafka" && strings.Contains(manifest, "-adapter-url") {
				t.Errorf("manifest must not have an -adapter-url arg in kafka mode:\n%s", manifest)
			}
			if !strings.Contains(manifest, "name: "+harnessCredentialsSecret) {
				t.Errorf("manifest does not reference the credentials secret %s:\n%s",
					harnessCredentialsSecret, manifest)
			}

			for _, doc := range strings.Split(manifest, "---") {
				var obj map[string]any
				if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
					t.Errorf("manifest document is not valid YAML: %v:\n%s", err, doc)
				}
			}
		})
	}
}
