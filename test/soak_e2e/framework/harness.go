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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/functions-dev/func-operator/test/utils"
)

const (
	// harnessName is the name of the harness deployment/service/route.
	harnessName = "soak-harness"
	// harnessPort is the port the harness listens on.
	harnessPort = 8080
	// harnessCredentialsSecret is the name of the secret (in the test
	// namespace) holding the harness KafkaUser credentials.
	harnessCredentialsSecret = "soak-harness-user"
	// harnessVerifyGroup is the Kafka consumer group the harness verifies
	// sink topics with. It must match the group ACL prefix granted to the
	// harness KafkaUser.
	harnessVerifyGroup = "soak-harness"

	// adapterDeploymentName is the adapter manager deployment, and
	// adapterServiceName its notifications service (http delivery mode).
	// adapterConfigMapName is the ConfigMap that overrides the deployment's
	// defaults (the effective NOTIFICATIONS_MODE comes from there).
	adapterDeploymentName = "objectbucket-notifications-adapter-manager"
	adapterServiceName    = "objectbucket-notifications-adapter-notifications"
	adapterConfigMapName  = "objectbucket-notifications-adapter-config"
	adapterPort           = 8888
)

// detectAdapterDeliveryMode determines how the harness must deliver fake
// notifications to the adapter ("kafka" or "http" plus the HTTP endpoint
// URL, empty in kafka mode). The adapter's effective NOTIFICATIONS_MODE
// comes from the adapter ConfigMap when it exists (it overrides the
// deployment's env defaults), otherwise from the deployment env.
func detectAdapterDeliveryMode(c client.Client, operatorNamespace string) (mode, adapterURL string, err error) {
	adapterMode := ""

	cm := &corev1.ConfigMap{}
	if err := c.Get(context.Background(), types.NamespacedName{
		Name: adapterConfigMapName, Namespace: operatorNamespace,
	}, cm); err == nil {
		adapterMode = strings.ToLower(strings.TrimSpace(cm.Data["NOTIFICATIONS_MODE"]))
	} else if !apierrors.IsNotFound(err) {
		return "", "", fmt.Errorf("getting the adapter ConfigMap %s/%s: %w",
			operatorNamespace, adapterConfigMapName, err)
	}

	if adapterMode == "" {
		dep := &appsv1.Deployment{}
		if err := c.Get(context.Background(), types.NamespacedName{
			Name: adapterDeploymentName, Namespace: operatorNamespace,
		}, dep); err != nil {
			return "", "", fmt.Errorf("getting the adapter deployment %s/%s: %w",
				operatorNamespace, adapterDeploymentName, err)
		}
	outer:
		for _, container := range dep.Spec.Template.Spec.Containers {
			for _, env := range container.Env {
				if env.Name == "NOTIFICATIONS_MODE" {
					adapterMode = strings.ToLower(strings.TrimSpace(env.Value))
					break outer
				}
			}
		}
	}

	if adapterMode == "" {
		return "", "", fmt.Errorf("cannot determine the adapter NOTIFICATIONS_MODE (neither ConfigMap %s nor deployment %s in %s)",
			adapterConfigMapName, adapterDeploymentName, operatorNamespace)
	}
	if adapterMode != "http" && adapterMode != "kafka" {
		return "", "", fmt.Errorf("unsupported adapter NOTIFICATIONS_MODE %q", adapterMode)
	}

	if adapterMode == "http" {
		return "http", fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/",
			adapterServiceName, operatorNamespace, adapterPort), nil
	}
	return "kafka", "", nil
}

// deployHarness builds the verifier binary (test/soak_e2e/verifier), builds
// and pushes a container image for it into the test registry, deploys it into
// the given namespace and exposes it via an OpenShift Route. It returns the
// external route host through which the harness is reached from the tests.
func deployHarness(cfg *Config, namespace string) (string, error) {
	if err := buildAndPushHarnessImage(); err != nil {
		return "", err
	}

	// The harness reads its Kafka credentials from the copied KafkaUser
	// secret.
	if err := copyKafkaUserSecret(cfg, harnessKafkaUser, namespace, harnessCredentialsSecret); err != nil {
		return "", err
	}

	manifest := harnessManifest(cfg, namespace, harnessImage)

	if _, err := applyKubectlManifest(manifest); err != nil {
		return "", fmt.Errorf("deploying the harness: %w", err)
	}

	if _, err := utils.RunCmd("kubectl", "wait", "--for=condition=Available",
		"deployment/"+harnessName, "-n", namespace, "--timeout=600s"); err != nil {
		return "", fmt.Errorf("waiting for the harness deployment: %w", err)
	}

	routeHost, err := exposeServiceRoute(namespace, harnessName)
	if err != nil {
		return "", err
	}

	harnessURL = "http://" + routeHost
	if err := waitHarnessHealthy(); err != nil {
		return "", err
	}
	return harnessURL, nil
}

// harnessManifest renders the harness Deployment+Service manifest. The
// container args depend on the detected adapter delivery mode (see
// detectAdapterDeliveryMode).
func harnessManifest(cfg *Config, namespace, image string) string {
	args := []string{
		"-brokers=" + cfg.KafkaBootstrapServer,
		"-kafka-user=$(KAFKA_USER)",
		"-kafka-password=$(KAFKA_PASSWORD)",
		"-sasl-mechanism=SCRAM-SHA-512",
		"-notifications-topic=" + cfg.NotificationsTopic,
		"-delivery-mode=" + cfg.AdapterDeliveryMode,
	}
	if cfg.AdapterDeliveryMode == "http" {
		args = append(args, "-adapter-url="+cfg.AdapterURL)
	}
	args = append(args,
		"-topic-prefix=soak-",
		"-group="+harnessVerifyGroup,
		fmt.Sprintf("-addr=:%d", harnessPort),
	)
	argsYAML := ""
	for _, arg := range args {
		argsYAML += "            - " + arg + "\n"
	}

	return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  replicas: 1
  selector:
    matchLabels:
      app: %[1]s
  template:
    metadata:
      labels:
        app: %[1]s
    spec:
      imagePullSecrets:
        - name: %[5]s
      containers:
        - name: harness
          image: %[3]s
          args:
%[6]s          env:
            - name: KAFKA_USER
              valueFrom:
                secretKeyRef:
                  name: %[7]s
                  key: user
            - name: KAFKA_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: %[7]s
                  key: password
          ports:
            - containerPort: %[4]d
          readinessProbe:
            httpGet:
              path: /healthz
              port: %[4]d
            initialDelaySeconds: 2
            periodSeconds: 2
---
apiVersion: v1
kind: Service
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  selector:
    app: %[1]s
  ports:
    - port: %[4]d
      targetPort: %[4]d
`,
		harnessName, namespace, image, harnessPort, registryPullSecretName,
		argsYAML, harnessCredentialsSecret)
}

var (
	// harnessKafkaUser is the KafkaUser created for the harness deployment.
	harnessKafkaUser string
	// harnessImage is the image reference of the pushed harness image.
	harnessImage string
	// harnessURL is the external URL of the running harness.
	harnessURL string
)

// buildAndPushHarnessImage builds the verifier binary for the cluster's
// platform and pushes a scratch-based image into the test registry.
func buildAndPushHarnessImage() error {
	root, err := projectRoot()
	if err != nil {
		return err
	}

	dir, err := os.MkdirTemp("", "soak-harness-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	goarch := os.Getenv("SOAK_GOARCH")
	if goarch == "" {
		goarch = "amd64"
	}
	binary := filepath.Join(dir, "harness")
	cmd := exec.Command("go", "build", "-o", binary,
		filepath.Join(root, "test", "soak_e2e", "verifier"))
	cmd.Env = append(os.Environ(),
		"CGO_ENABLED=0", "GOOS=linux", "GOARCH="+goarch)
	if out, err := utils.Run(cmd); err != nil {
		return fmt.Errorf("building the harness binary: %w: %s", err, out)
	}

	dockerfile := filepath.Join(dir, "Dockerfile")
	if err := os.WriteFile(dockerfile, []byte("FROM scratch\nADD harness /harness\nENTRYPOINT [\"/harness\"]\n"), 0o600); err != nil {
		return err
	}

	harnessImage = fmt.Sprintf("%s/soak-harness:%s", os.Getenv("REGISTRY"), strings.ToLower(rand.String(8)))

	pushArgs := []string{"push"}
	if registryInsecure() {
		pushArgs = append(pushArgs, "--tls-verify=false")
	}
	pushArgs = append(pushArgs, harnessImage)

	buildCmd := exec.Command("podman", "build", "-t", harnessImage, dir)
	if out, err := utils.Run(buildCmd); err != nil {
		return fmt.Errorf("building the harness image: %w: %s", err, out)
	}
	pushCmd := exec.Command("podman", pushArgs...)
	if out, err := utils.Run(pushCmd); err != nil {
		return fmt.Errorf("pushing the harness image: %w: %s", err, out)
	}
	return nil
}

func registryInsecure() bool {
	v := os.Getenv("REGISTRY_INSECURE")
	return v == "true" || v == "1"
}

// waitHarnessHealthy polls the harness health endpoint through its route
// until it answers (routes may take a while to settle).
func waitHarnessHealthy() error {
	var lastErr error
	for attempt := 0; attempt < 60; attempt++ {
		if _, err := httpGet(harnessURL + "/healthz"); err == nil {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(5 * time.Second)
	}
	return fmt.Errorf("harness not healthy at %s: %w", harnessURL, lastErr)
}

func httpGet(url string) ([]byte, error) {
	client := &http.Client{Timeout: 30 * time.Second} //nolint:gosec // test harness
	resp, err := client.Get(url)                      //nolint:gosec // test harness
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s returned status %d: %s", url, resp.StatusCode, body)
	}
	return body, nil
}

// harnessInject produces a fake S3 notification for the given bucket and key
// into the Kafka notifications topic consumed by the adapter. It retries on
// transient HTTP errors (route settling, harness restarts during failover).
func harnessInject(ctx context.Context, bucket, key string) error {
	u := fmt.Sprintf("%s/inject?bucket=%s&key=%s",
		harnessURL, url.QueryEscape(bucket), url.QueryEscape(key))

	var lastErr error
	for attempt := 0; attempt < 6; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt > 0 {
			time.Sleep(5 * time.Second)
		}
		if _, err := httpPost(u); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	return fmt.Errorf("injecting key %s into bucket %s: %w", key, bucket, lastErr)
}

// harnessSubscribe adds a Kafka topic to the set of topics the harness
// verifies. Scenarios call it before their first invocation, so that no sink
// event can be missed.
func harnessSubscribe(topic string) error {
	u := fmt.Sprintf("%s/subscribe?topic=%s", harnessURL, url.QueryEscape(topic))
	if _, err := httpPost(u); err != nil {
		return fmt.Errorf("subscribing the harness to topic %s: %w", topic, err)
	}
	return nil
}

// harnessCheck polls the harness until the given key has been recorded or
// the timeout elapses. It returns whether the key was seen.
func harnessCheck(ctx context.Context, key string, timeout time.Duration) (bool, error) {
	u := fmt.Sprintf("%s/check?key=%s", harnessURL, url.QueryEscape(key))

	deadline := time.Now().Add(timeout)
	for {
		var result struct {
			Key  string `json:"key"`
			Seen bool   `json:"seen"`
		}
		if err := httpGetJSON(u, &result); err != nil {
			// Transient errors (harness restart, route hiccup): retry until
			// the deadline.
			_ = err
		} else if result.Seen {
			return true, nil
		}

		if time.Now().After(deadline) || ctx.Err() != nil {
			return false, ctx.Err()
		}
		time.Sleep(2 * time.Second)
	}
}

// harnessStats returns the number of keys recorded by the harness.
func harnessStats() (int, error) {
	var stats struct {
		Keys int `json:"keys"`
	}
	if err := httpGetJSON(harnessURL+"/stats", &stats); err != nil {
		return 0, err
	}
	return stats.Keys, nil
}

// jsonUnmarshal is a small indirection used by httpGetJSON.
func jsonUnmarshal(body []byte, out any) error {
	return json.Unmarshal(body, out)
}
