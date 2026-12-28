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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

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
	// in the test namespace so deployed functions and the harness can pull
	// their images.
	registryPullSecretName = "func-e2e-registry-creds"
	// imageRegistryNamespace is the namespace of the OpenShift image registry.
	imageRegistryNamespace = "openshift-image-registry"
	// registryTokenDuration is how long the push service account token issued
	// by setupFunctionRegistry remains valid.
	registryTokenDuration = "24h"

	// noobaaStorageClassName is the NooBaa storage class backing the
	// ObjectBucketClaims created by the suites. It must match the
	// NOOBAA_ADAPTER_STORAGECLASS_PATTERN configured on the
	// objectbucket-notifications-adapter.
	noobaaStorageClassName = "openshift-storage.noobaa.io"
)

// setupFunctionRegistry ensures `func deploy` and the harness image push have
// a registry to push to. It mirrors test/sources_e2e: when the REGISTRY
// environment variable is set it is a no-op; otherwise the OpenShift
// integrated image registry is used (a push namespace/service account is
// created, podman is logged in, and REGISTRY/REGISTRY_INSECURE are exported).
func setupFunctionRegistry() error {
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
	// It is passed via stdin (--password-stdin) so it never appears in the
	// logged command line (utils.Run prints "running: <command>").
	tokenOut, err := utils.RunCmd("kubectl", "create", "token", funcE2ERegistrySA,
		"-n", funcE2EImagesNamespace, "--duration="+registryTokenDuration)
	if err != nil {
		return fmt.Errorf("creating registry service account token: %w", err)
	}
	token := strings.TrimSpace(tokenOut)
	if token == "" {
		return fmt.Errorf("registry service account token is empty")
	}

	cmd := exec.Command("podman", "login",
		"--username", funcE2ERegistrySA,
		"--password-stdin",
		"--tls-verify=false",
		host)
	cmd.Stdin = strings.NewReader(token)
	if _, err := utils.Run(cmd); err != nil {
		return fmt.Errorf("podman login to the image registry: %w", err)
	}

	registry = host + "/" + funcE2EImagesNamespace
	registryToken = token
	if err := os.Setenv("REGISTRY", registry); err != nil {
		return err
	}
	return os.Setenv("REGISTRY_INSECURE", "true")
}

var (
	// registry is the registry images are pushed to (set by
	// setupFunctionRegistry when it configures one).
	registry string
	// registryToken is the pull token for the images pushed to registry.
	registryToken string
)

// createRegistryPullSecret creates a docker-registry secret named
// registryPullSecretName in the given namespace, allowing the deployed
// function pods to pull their images. It is a no-op when the registry was
// configured externally via REGISTRY (e.g. the local Kind registry, which
// does not require pull secrets).
func createRegistryPullSecret(namespace string) error {
	if registry == "" {
		return nil
	}

	// Build the .dockerconfigjson and pass it via a temp file, so the token
	// never appears in the logged command line (utils.Run prints "running:
	// <command>").
	auth := base64.StdEncoding.EncodeToString(
		[]byte(funcE2ERegistrySA + ":" + registryToken))
	dockerConfig := fmt.Sprintf(`{"auths":{"%s":{"username":"%s","auth":"%s"}}}`,
		registryHost(), funcE2ERegistrySA, auth)

	configFile, err := os.CreateTemp("", "registry-pull-secret-*.json")
	if err != nil {
		return fmt.Errorf("creating temp docker config file: %w", err)
	}
	defer os.Remove(configFile.Name())
	defer configFile.Close()
	if _, err := configFile.WriteString(dockerConfig); err != nil {
		return fmt.Errorf("writing temp docker config file: %w", err)
	}

	_, err = utils.RunCmd("kubectl", "create", "secret", "docker-registry", registryPullSecretName,
		"-n", namespace,
		"--from-file=.dockerconfigjson="+configFile.Name())
	if err != nil {
		return fmt.Errorf("creating registry pull secret in %s: %w", namespace, err)
	}
	return nil
}

// registryHost returns the host part of the configured registry.
func registryHost() string {
	host := registry
	if i := strings.Index(host, "/"); i >= 0 {
		host = host[:i]
	}
	return host
}

// projectRoot returns the repository root (used to build the harness image
// from the verifier package).
func projectRoot() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(wd, "go.mod")); err == nil {
			return wd, nil
		}
		parent := filepath.Dir(wd)
		if parent == wd {
			return "", fmt.Errorf("could not find go.mod above %s", wd)
		}
		wd = parent
	}
}

// createNamespace creates a random test namespace and returns its name.
func createNamespace() (string, error) {
	name := fmt.Sprintf("soak-e2e-%s", rand.String(8))
	if _, err := utils.RunCmd("kubectl", "create", "namespace", name); err != nil {
		return "", fmt.Errorf("creating namespace %s: %w", name, err)
	}
	return name, nil
}

// deleteNamespace deletes the given namespaces (ignore-missing).
func deleteNamespace(namespaces ...string) error {
	for _, ns := range namespaces {
		if _, err := utils.RunCmd("kubectl", "delete", "namespace", ns,
			"--ignore-not-found", "--wait=false"); err != nil {
			return fmt.Errorf("deleting namespace %s: %w", ns, err)
		}
	}
	return nil
}

// createObjectBucketClaim creates an ObjectBucketClaim backed by NooBaa in
// the given namespace. The claim's name is also the name of the ConfigMap and
// Secret holding the bucket credentials once the claim is bound.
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

// waitForObjectBucketClaim waits until the ObjectBucketClaim is bound.
func waitForObjectBucketClaim(namespace, name string) error {
	if _, err := utils.RunCmd("kubectl", "wait", "--for=jsonpath={.status.phase}=Bound",
		"objectbucketclaim/"+name, "-n", namespace, "--timeout=600s"); err != nil {
		return fmt.Errorf("waiting for ObjectBucketClaim %s/%s to be bound: %w", namespace, name, err)
	}
	return nil
}

// objectBucketClaimExists reports whether the ObjectBucketClaim (or the
// ConfigMap/Secret named after it) still exists.
func objectBucketClaimExists(namespace, name string) (bool, error) {
	out, err := utils.RunCmd("kubectl", "get", "objectbucketclaim", name,
		"-n", namespace, "-o", "name", "--ignore-not-found")
	if err != nil {
		return false, fmt.Errorf("getting ObjectBucketClaim %s/%s: %w", namespace, name, err)
	}
	return strings.TrimSpace(out) != "", nil
}

// bucketNameForClaim returns the actual bucket name bound to the given
// ObjectBucketClaim, from the claim's ConfigMap.
func bucketNameForClaim(namespace, obcName string) (string, error) {
	out, err := utils.RunCmd("kubectl", "get", "configmap", obcName,
		"-n", namespace, "-o", "jsonpath={.data.BUCKET_NAME}")
	if err != nil {
		return "", fmt.Errorf("getting bucket name from ConfigMap %s/%s: %w", namespace, obcName, err)
	}
	name := strings.TrimSpace(out)
	if name == "" {
		return "", fmt.Errorf("ConfigMap %s/%s has no BUCKET_NAME", namespace, obcName)
	}
	return name, nil
}

// exposeServiceRoute exposes the given service (in the given namespace) as an
// OpenShift Route and returns the route's external host name. The route is
// deleted along with its namespace, so no explicit cleanup is needed.
func exposeServiceRoute(namespace, serviceName string) (string, error) {
	if _, err := utils.RunCmd("oc", "expose", "svc", serviceName, "-n", namespace); err != nil {
		if !strings.Contains(err.Error(), "AlreadyExists") {
			return "", fmt.Errorf("exposing service %s/%s as a route: %w", namespace, serviceName, err)
		}
	}

	host, err := utils.RunCmd("oc", "get", "route", serviceName, "-n", namespace,
		"-o", "jsonpath={.spec.host}")
	if err != nil {
		return "", fmt.Errorf("getting route %s/%s: %w", namespace, serviceName, err)
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return "", fmt.Errorf("route %s/%s has no host", namespace, serviceName)
	}
	return host, nil
}

// httpPost posts to the given URL. Non-2xx responses are errors; the response
// body is not returned (no caller uses it).
func httpPost(target string) error {
	httpClient := &http.Client{Timeout: 60 * time.Second}                             //nolint:gosec // test harness
	resp, err := httpClient.Post(target, "application/json", strings.NewReader("{}")) //nolint:gosec // test harness
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading response from %s: %w", target, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned status %d: %s", target, resp.StatusCode, body)
	}
	return nil
}

// httpGetJSON gets the given URL and decodes the JSON response body into out.
func httpGetJSON(url string, out any) error {
	client := &http.Client{Timeout: 30 * time.Second} //nolint:gosec // test harness
	resp, err := client.Get(url)                      //nolint:gosec // test harness
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading response from %s: %w", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned status %d: %s", url, resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decoding response from %s: %w", url, err)
	}
	return nil
}

func applyKubectlManifest(manifest string) (string, error) {
	c := exec.Command("kubectl", "apply", "-f", "-")
	c.Stdin = strings.NewReader(manifest)
	return utils.Run(c)
}

func deleteKubectl(resource, name, namespace string) (string, error) {
	cmd := exec.Command("kubectl", "delete", resource, name, "-n", namespace, "--ignore-not-found")
	return utils.Run(cmd)
}

func kubectlGetExists(resource, name, namespace string) (bool, error) {
	out, err := utils.RunCmd("kubectl", "get", resource, name, "-n", namespace,
		"-o", "name", "--ignore-not-found")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}
