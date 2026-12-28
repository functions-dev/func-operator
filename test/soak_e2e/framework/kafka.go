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
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"k8s.io/apimachinery/pkg/util/rand"

	"github.com/functions-dev/func-operator/test/utils"
)

// kafkaTopicLabel labels every KafkaTopic created by the suites, so that
// leftovers can be cleaned up on suite teardown even after failed runs.
const kafkaTopicLabel = "func-operator-soak-e2e"

// createKafkaTopic creates a Strimzi KafkaTopic on the e2e Kafka cluster.
func createKafkaTopic(cfg *Config, name string) error {
	manifest := fmt.Sprintf(`apiVersion: kafka.strimzi.io/v1
kind: KafkaTopic
metadata:
  name: %[1]s
  namespace: %[2]s
  labels:
    strimzi.io/cluster: %[3]s
    %[4]s: "true"
spec:
  partitions: 3
  replicas: 3
  config:
    retention.ms: 86400000
`, name, cfg.KafkaNamespace, cfg.KafkaCluster, kafkaTopicLabel)

	if _, err := applyKubectlManifest(manifest); err != nil {
		return fmt.Errorf("creating KafkaTopic %s: %w", name, err)
	}
	return nil
}

// deleteKafkaTopic deletes a Strimzi KafkaTopic created by createKafkaTopic.
func deleteKafkaTopic(cfg *Config, name string) error {
	if _, err := deleteKubectl("kafkatopic", name, cfg.KafkaNamespace); err != nil {
		return fmt.Errorf("deleting KafkaTopic %s: %w", name, err)
	}
	return nil
}

// kafkaTopicExists reports whether the KafkaTopic still exists.
func kafkaTopicExists(cfg *Config, name string) (bool, error) {
	return kubectlGetExists("kafkatopic", name, cfg.KafkaNamespace)
}

// waitForKafkaTopicReady waits until the given KafkaTopic is ready.
func waitForKafkaTopicReady(cfg *Config, name string) error {
	if _, err := utils.RunCmd("kubectl", "wait", "--for=condition=Ready",
		"kafkatopic/"+name, "-n", cfg.KafkaNamespace, "--timeout=600s"); err != nil {
		return fmt.Errorf("waiting for KafkaTopic %s: %w", name, err)
	}
	return nil
}

// deleteKafkaTopicsByLabel deletes every KafkaTopic created by the suites
// (the safety net for failed runs, where the scenario cleanup did not run).
func deleteKafkaTopicsByLabel(cfg *Config) error {
	cmd := exec.Command("kubectl", "delete", "kafkatopic",
		"-l", kafkaTopicLabel+"=true", "-n", cfg.KafkaNamespace, "--ignore-not-found")
	if out, err := utils.Run(cmd); err != nil {
		return fmt.Errorf("deleting leftover kafka topics: %w: %s", err, out)
	}
	return nil
}

// createHarnessKafkaUser creates the Strimzi KafkaUser used by the in-cluster
// test harness: it may consume (verify) every topic with the soak- prefix,
// and produce (inject) into the notifications topic consumed by the
// objectbucket-notifications-adapter. It returns the user's name.
func createHarnessKafkaUser(cfg *Config) (string, error) {
	name := "soak-harness-" + strings.ToLower(rand.String(6))

	manifest := fmt.Sprintf(`apiVersion: kafka.strimzi.io/v1
kind: KafkaUser
metadata:
  name: %[1]s
  namespace: %[2]s
  labels:
    strimzi.io/cluster: %[3]s
spec:
  authentication:
    type: scram-sha-512
  authorization:
    type: simple
    acls:
      - resource:
          type: topic
          name: "soak-"
          patternType: prefix
        operations: [Read, Describe]
        host: "*"
      - resource:
          type: group
          name: "soak-harness"
          patternType: prefix
        operations: [Read, Describe]
        host: "*"
      - resource:
          type: topic
          name: %[4]s
          patternType: literal
        operations: [Write, Describe]
        host: "*"
`, name, cfg.KafkaNamespace, cfg.KafkaCluster, cfg.NotificationsTopic)

	if _, err := applyKubectlManifest(manifest); err != nil {
		return "", fmt.Errorf("creating KafkaUser %s: %w", name, err)
	}
	return name, nil
}

// deleteKafkaUser deletes a Strimzi KafkaUser created by createHarnessKafkaUser.
func deleteKafkaUser(cfg *Config, name string) error {
	if _, err := deleteKubectl("kafkauser", name, cfg.KafkaNamespace); err != nil {
		return fmt.Errorf("deleting KafkaUser %s: %w", name, err)
	}
	return nil
}

// waitForKafkaUserReady waits until the given KafkaUser is ready.
func waitForKafkaUserReady(cfg *Config, name string) error {
	if _, err := utils.RunCmd("kubectl", "wait", "--for=condition=Ready",
		"kafkauser/"+name, "-n", cfg.KafkaNamespace, "--timeout=600s"); err != nil {
		return fmt.Errorf("waiting for KafkaUser %s: %w", name, err)
	}
	return nil
}

// copyKafkaUserSecret copies the credentials of the given Strimzi KafkaUser
// into a secret named secretName in the target namespace, with the keys
// expected by the harness deployment ("user" and "password"). Strimzi only
// stores the password in the user's secret; the username equals the
// KafkaUser's name.
func copyKafkaUserSecret(cfg *Config, kafkaUser, targetNamespace, secretName string) error {
	passwordB64, err := utils.RunCmd("kubectl", "get", "secret", kafkaUser,
		"-n", cfg.KafkaNamespace, "-o", "jsonpath={.data.password}")
	if err != nil {
		return fmt.Errorf("getting KafkaUser secret for %s: %w", kafkaUser, err)
	}
	password, err := base64Decode(strings.TrimSpace(passwordB64))
	if err != nil {
		return fmt.Errorf("decoding KafkaUser secret for %s: %w", kafkaUser, err)
	}

	// The password is passed via a temp file so it never appears in the
	// logged command line (utils.Run prints "running: <command>").
	passwordFile, err := os.CreateTemp("", "kafka-user-*.pass")
	if err != nil {
		return fmt.Errorf("creating temp password file: %w", err)
	}
	defer os.Remove(passwordFile.Name())
	defer passwordFile.Close()
	if _, err := passwordFile.WriteString(string(password)); err != nil {
		return fmt.Errorf("writing temp password file: %w", err)
	}

	if _, err := utils.RunCmd("kubectl", "create", "secret", "generic", secretName,
		"-n", targetNamespace,
		"--from-literal=user="+kafkaUser,
		"--from-file=password="+passwordFile.Name()); err != nil {
		return fmt.Errorf("creating Kafka credentials secret %s/%s: %w", targetNamespace, secretName, err)
	}
	return nil
}

func base64Decode(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(s)
}
