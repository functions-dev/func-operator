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
	"os"
	"path/filepath"

	"github.com/functions-dev/func-operator/test/utils"
)

// sinkFunctionName is the name of the function acting as the HTTP sink of
// the function-sink scenarios. One instance is deployed per suite and shared
// by all scenarios; it forwards every S3 record it receives to the harness,
// which records the object keys for verification.
const sinkFunctionName = "soak-sink"

// sinkFunctionPort is the port the function service listens on.
const sinkFunctionPort = 80

// deploySinkFunction creates a Go cloudevents function with the func CLI,
// replaces its handler with sinkFunctionSource (which forwards received S3
// notifications to the harness), and deploys it into the given namespace.
// The raw deployer with scale min 1 is used so the function pod keeps
// running.
func deploySinkFunction(namespace string) error {
	dir, err := os.MkdirTemp("", "soak-sink-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	functionDir := filepath.Join(dir, sinkFunctionName)
	if out, err := utils.RunFunc("create", "-l", "go", "-t", "cloudevents", functionDir); err != nil {
		return fmt.Errorf("func create: %w: %s", err, out)
	}

	if err := os.WriteFile(filepath.Join(functionDir, "function.go"),
		[]byte(sinkFunctionSource), 0o600); err != nil {
		return err
	}

	// Append the deployment configuration to the func.yaml created by
	// `func create` (do not overwrite it).
	funcYAMLPath := filepath.Join(functionDir, "func.yaml")
	existing, err := os.ReadFile(funcYAMLPath)
	if err != nil {
		return err
	}
	funcYAML := fmt.Sprintf(`
# soak e2e deployment configuration
deployer: raw
deploy:
  imagePullSecret: %[1]s
scale:
  min: 1
  max: 1
run:
  envs:
    - name: HARNESS_URL
      value: "http://%[2]s.%[3]s.svc.cluster.local:%[4]d"
`, registryPullSecretName, harnessName, namespace, harnessPort)
	if err := os.WriteFile(funcYAMLPath,
		append(existing, []byte(funcYAML)...), 0o600); err != nil {
		return err
	}

	out, err := utils.RunFuncDeploy(functionDir,
		utils.WithNamespace(namespace),
		utils.WithDeployer("raw"))
	if err != nil {
		return fmt.Errorf("func deploy %s: %w: %s", sinkFunctionName, err, out)
	}
	return nil
}

// sinkFunctionSource is the Go function handler deployed by
// deploySinkFunction. For every S3 notification CloudEvent it receives it
// POSTs each contained record to the harness /record endpoint, which decouples
// verification from the function pod's logs (see test/soak_e2e/README.md).
const sinkFunctionSource = `package function

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/cloudevents/sdk-go/v2/event"
)

// MyFunction is your function's implementation.
type MyFunction struct{}

// New constructs an instance of your function.
func New() *MyFunction {
	return &MyFunction{}
}

type s3Notification struct {
	Records []struct {
		EventName string ` + "`json:\"eventName\"`" + `
		S3        struct {
			Bucket struct {
				Name string ` + "`json:\"name\"`" + `
			} ` + "`json:\"bucket\"`" + `
			Object struct {
				Key string ` + "`json:\"key\"`" + `
			} ` + "`json:\"object\"`" + `
		} ` + "`json:\"s3\"`" + `
	} ` + "`json:\"Records\"`" + `
	// The func Kafka runtime wraps the original notification CloudEvent as
	// the data of a new one (kafkaMessageToEvent), in which case the S3
	// records are nested under "data".
	Data *struct {
		Records []struct {
			EventName string ` + "`json:\"eventName\"`" + `
			S3        struct {
				Bucket struct {
					Name string ` + "`json:\"name\"`" + `
				} ` + "`json:\"bucket\"`" + `
				Object struct {
					Key string ` + "`json:\"key\"`" + `
				} ` + "`json:\"object\"`" + `
			} ` + "`json:\"s3\"`" + `
		} ` + "`json:\"Records\"`" + `
	} ` + "`json:\"data\"`" + `
}

func (n *s3Notification) records() []struct {
	EventName string
	Key       string
	Bucket    string
} {
	if len(n.Records) == 0 && n.Data != nil {
		n.Records = n.Data.Records
	}
	records := make([]struct {
		EventName string
		Key       string
		Bucket    string
	}, 0, len(n.Records))
	for _, r := range n.Records {
		records = append(records, struct {
			EventName string
			Key       string
			Bucket    string
		}{r.EventName, r.S3.Object.Key, r.S3.Bucket.Name})
	}
	return records
}

// Handle forwards every S3 object key in the received CloudEvent to the soak
// harness, which records it for verification.
func (f *MyFunction) Handle(e event.Event) (*event.Event, error) {
	var notification s3Notification
	if err := json.Unmarshal(e.Data(), &notification); err != nil {
		fmt.Printf("SOAK_SINK error parsing event data: %v\n", err)
	}

	harnessURL := os.Getenv("HARNESS_URL")
	client := &http.Client{Timeout: 30 * time.Second}
	for _, record := range notification.records() {
		body, _ := json.Marshal(map[string]string{
			"key":    record.Key,
			"bucket": record.Bucket,
			"event":  record.EventName,
		})
		resp, err := client.Post(harnessURL+"/record", "application/json", bytes.NewReader(body))
		if err != nil {
			fmt.Printf("SOAK_SINK forward error for key=%s: %v\n", record.Key, err)
			continue
		}
		resp.Body.Close()
		fmt.Printf("SOAK_SINK forwarded key=%s bucket=%s event=%s\n",
			record.Key, record.Bucket, record.EventName)
	}

	ret := event.New()
	ret.SetType("function.response")
	ret.SetID("response-" + e.ID())
	ret.SetSource("function")
	if err := ret.SetData(event.ApplicationJSON, map[string]string{"message": "OK"}); err != nil {
		return nil, err
	}
	return &ret, nil
}
`

// sinkFunctionURI returns the in-cluster URI of the sink function.
func sinkFunctionURI(namespace string) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d",
		sinkFunctionName, namespace, sinkFunctionPort)
}
