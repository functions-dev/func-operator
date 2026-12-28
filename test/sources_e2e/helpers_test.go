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

package sources_e2e

import (
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2" // nolint:revive,staticcheck
	. "github.com/onsi/gomega"    // nolint:revive,staticcheck
	"k8s.io/apimachinery/pkg/util/rand"

	"github.com/functions-dev/func-operator/test/utils"
)

const (
	// funcE2EImagesNamespace is the namespace hosting function images pushed
	// by the e2e tests when running against the OpenShift image registry.
	funcE2EImagesNamespace = "func-e2e-images"
	// funcE2ERegistrySA is the service account granted push access to
	// funcE2EImagesNamespace.
	funcE2ERegistrySA = "func-e2e-pusher"
	// registryPullSecretName is the name of the docker-registry secret created
	// in each test namespace so deployed functions can pull their images.
	registryPullSecretName = "func-e2e-registry-creds"
	// imageRegistryNamespace is the namespace of the OpenShift image registry.
	imageRegistryNamespace = "openshift-image-registry"
	// registryTokenDuration is how long the push service account token issued
	// by setupFunctionRegistry remains valid.
	registryTokenDuration = "24h"

	// noobaaStorageClassName is the NooBaa storage class backing the
	// ObjectBucketClaims created by the e2e tests. It must match the
	// NOOBAA_ADAPTER_STORAGECLASS_PATTERN configured on the
	// objectbucket-notifications-adapter.
	noobaaStorageClassName = "openshift-storage.noobaa.io"

	// s3UploaderImage is the image used for the one-shot pods that upload test
	// objects to the claimed buckets.
	s3UploaderImage = "amazon/aws-cli:latest"

	// Kafka-related defaults for the e2e test cluster: a Strimzi Kafka cluster
	// named "my-cluster" running in the "kafka" namespace, with SASL/SCRAM-SHA-512
	// enabled on port 9095 (see hack/noobaa-kafka-connection-setup.sh). The
	// ObjectBucket notifications flow through the "mcg-adapter-notifications"
	// topic on the same cluster.
	// kafkaNamespace is the namespace of the Strimzi Kafka cluster the e2e
	// tests create their KafkaTopics and KafkaUsers in.
	kafkaNamespace = "kafka"
	// kafkaClusterName is the name of the Strimzi Kafka cluster.
	kafkaClusterName = "my-cluster"
	// kafkaBootstrapServers is the SASL bootstrap address of the Kafka cluster.
	kafkaBootstrapServers = "my-cluster-kafka-bootstrap.kafka.svc:9095"
)

var (
	setupOpenShiftRegistryOnce sync.Once
	setupOpenShiftRegistryErr  error

	// openShiftRegistryHost and openShiftRegistryToken are set when the
	// OpenShift image registry setup ran; they are used to create pull
	// secrets in the test namespaces.
	openShiftRegistryHost  string
	openShiftRegistryToken string
)

// setupFunctionRegistry ensures `func deploy` has a registry to push to.
//
// When the REGISTRY environment variable is set (e.g. the local Kind registry
// used by the test/e2e suite), it is a no-op. Otherwise it assumes the current
// kubeconfig points at an OpenShift cluster with the integrated image
// registry: it discovers the registry's default route, creates a namespace and
// service account for pushes, logs podman in with the service account token,
// and exports REGISTRY and REGISTRY_INSECURE so that utils.RunFuncDeploy pushes
// there (images are served over the route's TLS with a cluster-internal CA,
// hence insecure mode).
func setupFunctionRegistry() error {
	setupOpenShiftRegistryOnce.Do(func() {
		setupOpenShiftRegistryErr = setupOpenShiftRegistry()
	})
	return setupOpenShiftRegistryErr
}

func setupOpenShiftRegistry() error {
	if os.Getenv("REGISTRY") != "" {
		// Registry pre-configured externally (e.g. Kind registry); nothing to do.
		return nil
	}

	out, err := utils.RunCmd("kubectl", "get", "route", "default-route",
		"-n", imageRegistryNamespace, "-o", "jsonpath={.spec.host}")
	if err != nil {
		return fmt.Errorf("getting the OpenShift image registry default route: %w", err)
	}
	host := strings.TrimSpace(out)
	if host == "" {
		return fmt.Errorf("the OpenShift image registry default route is empty")
	}

	// Namespace, service account and role binding for image pushes.
	manifest := fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %[1]s
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: %[2]s
  namespace: %[1]s
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: func-e2e-images-image-builder
  namespace: %[1]s
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: system:image-builder
subjects:
  - kind: ServiceAccount
    name: %[2]s
    namespace: %[1]s
`, funcE2EImagesNamespace, funcE2ERegistrySA)

	if _, err := applyKubectlManifest(manifest); err != nil {
		return fmt.Errorf("creating registry namespace, service account and role binding: %w", err)
	}

	// Token used both for podman push (via podman login) and for image pulls
	// (via the docker-registry secrets created by createRegistryPullSecret).
	tokenOut, err := utils.RunCmd("kubectl", "create", "token", funcE2ERegistrySA,
		"-n", funcE2EImagesNamespace, "--duration="+registryTokenDuration)
	if err != nil {
		return fmt.Errorf("creating registry service account token: %w", err)
	}
	token := strings.TrimSpace(tokenOut)
	if token == "" {
		return fmt.Errorf("registry service account token is empty")
	}

	// Log podman in so `func deploy` (pack builder) can push images.
	cmd := exec.Command("podman", "login",
		"--username", funcE2ERegistrySA,
		"--password", token,
		"--tls-verify=false",
		host)
	if _, err := utils.Run(cmd); err != nil {
		return fmt.Errorf("podman login to the image registry: %w", err)
	}

	// Point func deploy at the registry.
	if err := os.Setenv("REGISTRY", host+"/"+funcE2EImagesNamespace); err != nil {
		return err
	}
	if err := os.Setenv("REGISTRY_INSECURE", "true"); err != nil {
		return err
	}

	openShiftRegistryHost = host
	openShiftRegistryToken = token
	return nil
}

// createRegistryPullSecret creates a docker-registry secret named
// registryPullSecretName in the given namespace, allowing function pods to
// pull the images pushed by the e2e tests. It is a no-op when the registry
// was configured externally via REGISTRY (e.g. the local Kind registry, which
// does not require pull secrets).
func createRegistryPullSecret(namespace string) error {
	if openShiftRegistryHost == "" {
		return nil
	}

	_, err := utils.RunCmd("kubectl", "create", "secret", "docker-registry", registryPullSecretName,
		"-n", namespace,
		"--docker-server="+openShiftRegistryHost,
		"--docker-username="+funcE2ERegistrySA,
		"--docker-password="+openShiftRegistryToken)
	if err != nil {
		return fmt.Errorf("creating registry pull secret in %s: %w", namespace, err)
	}
	return nil
}

// createObjectBucketClaim creates an ObjectBucketClaim backed by NooBaa in the
// given namespace. The OBC's name is also the name of the ConfigMap and Secret
// that provide the bucket credentials once the claim is bound.
func createObjectBucketClaim(namespace, name string) error {
	manifest := fmt.Sprintf(`apiVersion: objectbucket.io/v1alpha1
kind: ObjectBucketClaim
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  generateBucketName: %[1]s
  storageClassName: %[3]s
`, name, namespace, noobaaStorageClassName)

	if _, err := applyKubectlManifest(manifest); err != nil {
		return fmt.Errorf("creating ObjectBucketClaim %s/%s: %w", namespace, name, err)
	}
	return nil
}

// waitForObjectBucketClaim waits until the ObjectBucketClaim is bound, i.e.
// until its ConfigMap and Secret are available. Note that the OBC exposes
// Bound as status.phase (it has no conditions), so the wait uses a jsonpath.
func waitForObjectBucketClaim(namespace, name string) error {
	if _, err := utils.RunCmd("kubectl", "wait", "--for=jsonpath={.status.phase}=Bound",
		"objectbucketclaim/"+name, "-n", namespace, "--timeout=600s"); err != nil {
		return fmt.Errorf("waiting for ObjectBucketClaim %s/%s to be bound: %w", namespace, name, err)
	}
	return nil
}

// deleteObjectBucketClaim deletes an ObjectBucketClaim created by
// createObjectBucketClaim.
func deleteObjectBucketClaim(namespace, name string) error {
	if _, err := deleteKubectl("objectbucketclaim", name, namespace); err != nil {
		return fmt.Errorf("deleting ObjectBucketClaim %s/%s: %w", namespace, name, err)
	}
	return nil
}

// uploadObjectToBucket uploads a small test object with the given key to the
// bucket claimed by the ObjectBucketClaim obcName. It runs a one-shot aws-cli
// pod in the claim's namespace; the pod picks up the bucket credentials from
// the OBC's Secret (AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY) and its
// endpoint/addressing from the OBC's ConfigMap (BUCKET_HOST / BUCKET_NAME /
// BUCKET_PORT). The NooBaa S3 endpoint uses a certificate signed by the
// cluster service CA, which is available to every pod at
// /var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt.
func uploadObjectToBucket(namespace, obcName, key string) error {
	podName := "s3-upload-" + randString(8)

	manifest := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  restartPolicy: Never
  containers:
    - name: uploader
      image: %[3]s
      command: ["sh", "-c"]
      args:
        - >-
          echo "objectbucketsource e2e" > /tmp/object &&
          AWS_CA_BUNDLE=/var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt
          AWS_ENDPOINT_URL=https://$(BUCKET_HOST):$(BUCKET_PORT)
          aws s3 cp /tmp/object "s3://$(BUCKET_NAME)/%[4]s"
      envFrom:
        - secretRef:
            name: %[5]s
        - configMapRef:
            name: %[5]s
`, podName, namespace, s3UploaderImage, key, obcName)

	if _, err := applyKubectlManifest(manifest); err != nil {
		return fmt.Errorf("creating uploader pod %s/%s: %w", namespace, podName, err)
	}

	// Delete the pod even when the upload fails, so failed attempts do not
	// leave Completed pods around.
	defer func() {
		_, _ = deleteKubectl("pod", podName, namespace)
	}()

	if _, err := utils.RunCmd("kubectl", "wait", "--for=jsonpath={.status.phase}=Succeeded",
		"pod/"+podName, "-n", namespace, "--timeout=600s"); err != nil {
		logs, _ := utils.RunCmd("kubectl", "logs", "pod/"+podName, "-n", namespace)
		return fmt.Errorf("waiting for uploader pod %s/%s: %w\npod logs:\n%s",
			namespace, podName, err, logs)
	}

	logs, err := utils.RunCmd("kubectl", "logs", "pod/"+podName, "-n", namespace)
	if err != nil {
		return fmt.Errorf("reading uploader pod %s/%s logs: %w", namespace, podName, err)
	}
	if !strings.Contains(logs, "upload:") {
		return fmt.Errorf("uploader pod %s/%s did not report an upload; pod logs:\n%s",
			namespace, podName, logs)
	}
	return nil
}

// createKafkaTopic creates a Strimzi KafkaTopic on the e2e Kafka cluster.
func createKafkaTopic(name string) error {
	manifest := fmt.Sprintf(`apiVersion: kafka.strimzi.io/v1
kind: KafkaTopic
metadata:
  name: %[1]s
  namespace: %[2]s
  labels:
    strimzi.io/cluster: %[3]s
spec:
  partitions: 3
  replicas: 3
  config:
    retention.ms: 86400000
`, name, kafkaNamespace, kafkaClusterName)

	if _, err := applyKubectlManifest(manifest); err != nil {
		return fmt.Errorf("creating KafkaTopic %s: %w", name, err)
	}
	return nil
}

// deleteKafkaTopic deletes a Strimzi KafkaTopic created by createKafkaTopic.
func deleteKafkaTopic(name string) error {
	if _, err := deleteKubectl("kafkatopic", name, kafkaNamespace); err != nil {
		return fmt.Errorf("deleting KafkaTopic %s: %w", name, err)
	}
	return nil
}

// createKafkaUser creates a Strimzi KafkaUser with SCRAM-SHA-512
// authentication and ACLs allowing it to consume the given topic within the
// given consumer group.
func createKafkaUser(name, topic, consumerGroup string) error {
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
          name: %[4]s
          patternType: literal
        operations: [Read, Describe]
        host: "*"
      - resource:
          type: group
          name: %[5]s
          patternType: literal
        operations: [Read]
        host: "*"
`, name, kafkaNamespace, kafkaClusterName, topic, consumerGroup)

	if _, err := applyKubectlManifest(manifest); err != nil {
		return fmt.Errorf("creating KafkaUser %s: %w", name, err)
	}
	return nil
}

// deleteKafkaUser deletes a Strimzi KafkaUser created by createKafkaUser.
func deleteKafkaUser(name string) error {
	if _, err := deleteKubectl("kafkauser", name, kafkaNamespace); err != nil {
		return fmt.Errorf("deleting KafkaUser %s: %w", name, err)
	}
	return nil
}

// waitForKafkaTopicReady waits until the given KafkaTopic is ready.
func waitForKafkaTopicReady(name string) error {
	if _, err := utils.RunCmd("kubectl", "wait", "--for=condition=Ready",
		"kafkatopic/"+name, "-n", kafkaNamespace, "--timeout=600s"); err != nil {
		return fmt.Errorf("waiting for KafkaTopic %s: %w", name, err)
	}
	return nil
}

// waitForKafkaUserReady waits until the given KafkaUser is ready and its
// secret has been created.
func waitForKafkaUserReady(name string) error {
	if _, err := utils.RunCmd("kubectl", "wait", "--for=condition=Ready",
		"kafkauser/"+name, "-n", kafkaNamespace, "--timeout=600s"); err != nil {
		return fmt.Errorf("waiting for KafkaUser %s: %w", name, err)
	}
	return nil
}

// copyKafkaUserSecret copies the credentials of the given Strimzi KafkaUser
// into a secret named secretName in the target namespace, using the keys
// expected by the func Kafka runtime secret references ("user" and
// "password"). Strimzi only stores the password in the user's secret; the
// username equals the KafkaUser's name.
func copyKafkaUserSecret(kafkaUser, targetNamespace, secretName string) error {
	passwordB64, err := utils.RunCmd("kubectl", "get", "secret", kafkaUser,
		"-n", kafkaNamespace, "-o", "jsonpath={.data.password}")
	if err != nil {
		return fmt.Errorf("getting KafkaUser secret for %s: %w", kafkaUser, err)
	}
	password, err := base64Decode(strings.TrimSpace(passwordB64))
	if err != nil {
		return fmt.Errorf("decoding KafkaUser secret for %s: %w", kafkaUser, err)
	}

	if _, err := utils.RunCmd("kubectl", "create", "secret", "generic", secretName,
		"-n", targetNamespace,
		"--from-literal=user="+kafkaUser,
		"--from-literal=password="+password); err != nil {
		return fmt.Errorf("creating Kafka credentials secret %s/%s: %w", targetNamespace, secretName, err)
	}
	return nil
}

// createTestNamespace creates a random test namespace and registers its
// cleanup on success.
func createTestNamespace() string {
	namespace, err := utils.GetTestNamespace()
	Expect(err).NotTo(HaveOccurred())
	utils.DeferCleanupOnSuccess(func() {
		cleanupNamespaces(namespace)
	})
	return namespace
}

// cleanupNamespaces deletes the given namespaces.
func cleanupNamespaces(namespaces ...string) {
	By("Cleaning up namespaces")
	for _, ns := range namespaces {
		_, err := utils.RunCmd("kubectl", "delete", "namespace", ns, "--ignore-not-found")
		Expect(err).NotTo(HaveOccurred())
	}
}

// applyKubectlManifest applies the given YAML manifest via
// `kubectl apply -f -`.
func applyKubectlManifest(manifest string) (string, error) {
	c := exec.Command("kubectl", "apply", "-f", "-")
	c.Stdin = strings.NewReader(manifest)
	return utils.Run(c)
}

func deleteKubectl(resource, name, namespace string) (string, error) {
	cmd := exec.Command("kubectl", "delete", resource, name, "-n", namespace, "--ignore-not-found")
	return utils.Run(cmd)
}

func randString(n int) string {
	return rand.String(n)
}

func base64Decode(s string) (string, error) {
	decoded, err := base64.StdEncoding.DecodeString(s)
	return string(decoded), err
}
