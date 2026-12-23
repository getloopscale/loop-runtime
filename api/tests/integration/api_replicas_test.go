// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

// The harness of the tests that need more than one API replica: it builds the API and runs
// N containers of it against the test database, each with its own memory and a service
// account, as the pods of a Deployment have. Kubernetes is an HTTP server that knows one
// cell and the workflows a test gives it.

import (
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	// replicaImage is the base of the API's own image (api/Dockerfile).
	replicaImage       = "mirror.gcr.io/library/alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2"
	replicaBootTimeout = 60 * time.Second
)

// apiReplica is one running container of the API.
type apiReplica struct {
	container  string
	url        string
	metricsURL string
}

// logs is what the replica has written so far.
func (r *apiReplica) logs() string {
	out, _ := exec.Command("docker", "logs", r.container).CombinedOutput()
	return string(out)
}

func (r *apiReplica) running() bool {
	out, _ := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", r.container).Output()
	return strings.TrimSpace(string(out)) == "true"
}

// startAPIReplicas builds the API and starts n replicas that share the test database, the
// Kubernetes given and env. It returns once each one answers. Files named in env are read
// from shareDir, which every replica sees at the same path.
func startAPIReplicas(t *testing.T, n int, cluster *fakeKubernetes, shareDir string, env ...string) []*apiReplica {
	t.Helper()
	_ = testPool(t) // skips without a database, as every test of this package does
	apiURL, workerURL := os.Getenv("LOOP_RUNTIME_API_DATABASE_URL"), os.Getenv("LOOP_RUNTIME_WORKER_DATABASE_URL")
	if apiURL == "" || workerURL == "" {
		t.Skip("skipping: LOOP_RUNTIME_API_DATABASE_URL and LOOP_RUNTIME_WORKER_DATABASE_URL name the API's two roles")
	}
	build := exec.Command("go", "build", "-o", filepath.Join(cluster.dir, "api"), "../../cmd/")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the API: %v\n%s", err, out)
	}

	host, port, err := net.SplitHostPort(cluster.address)
	if err != nil {
		t.Fatal(err)
	}
	env = append([]string{
		"DATABASE_URL=" + apiURL,
		"LOOP_RUNTIME_WORKER_DATABASE_URL=" + workerURL,
		"KUBERNETES_SERVICE_HOST=" + host,
		"KUBERNETES_SERVICE_PORT=" + port,
		"CORE_KUBECONFIG=/cluster/kubeconfig", "CORE_KUBE_CONTEXT=test",
		"BUILD_KUBECONFIG=/cluster/kubeconfig", "BUILD_KUBE_CONTEXT=test",
		"CELL_0_KUBECONFIG=/cluster/kubeconfig", "CELL_0_KUBE_CONTEXT=test",
		"LOOP_RUNTIME_CLUSTER_ISSUER=test",
		"LOOP_RUNTIME_CUSTOM_DOMAIN_TLS=cell",
		// The API has no default mode; these replicas are local development.
		"LOOP_RUNTIME_ENV=development",
		"GITEA_URL=http://127.0.0.1:1", "GITEA_TOKEN=test",
		// Builds push under <host>/<prefix>/<tenant>/<project id>/<app> with a static Docker
		// config; the replicas never reach the registry.
		"REGISTRY_URL=registry.test/tenants",
		`LOOP_RUNTIME_BUILD_REGISTRY_CONFIG={"auths":{}}`,
	}, env...)

	replicas := make([]*apiReplica, n)
	for i := range replicas {
		replicas[i] = startAPIReplica(t, cluster.dir, shareDir, env)
	}
	for i, r := range replicas {
		waitForReplica(t, i, r)
	}
	return replicas
}

func startAPIReplica(t *testing.T, clusterDir, shareDir string, env []string) *apiReplica {
	t.Helper()
	port, metricsPort := freePort(t), freePort(t)
	r := &apiReplica{
		container:  "api-replica-" + strings.ToLower(rand.Text()),
		url:        fmt.Sprintf("http://127.0.0.1:%d", port),
		metricsURL: fmt.Sprintf("http://127.0.0.1:%d/metrics", metricsPort),
	}
	// The host's network: the database, the cluster and the test are on the loopback.
	args := []string{"run", "--detach", "--name", r.container, "--network", "host",
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"--volume", clusterDir + ":/cluster:ro",
		"--volume", clusterDir + "/serviceaccount:/var/run/secrets/kubernetes.io/serviceaccount:ro",
		"--volume", shareDir + ":" + shareDir + ":ro",
		"--env", fmt.Sprintf("PORT=%d", port),
		"--env", fmt.Sprintf("METRICS_PORT=%d", metricsPort)}
	for _, e := range env {
		args = append(args, "--env", e)
	}
	out, err := exec.Command("docker", append(args, replicaImage, "/cluster/api")...).CombinedOutput()
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "--force", r.container).Run() })
	if err != nil {
		t.Fatalf("start a replica: %v\n%s", err, out)
	}
	return r
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	return listener.Addr().(*net.TCPAddr).Port
}

func waitForReplica(t *testing.T, index int, r *apiReplica) {
	t.Helper()
	deadline := time.Now().Add(replicaBootTimeout)
	for time.Now().Before(deadline) {
		resp, err := http.Get(r.url + "/api/v1/health")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if !r.running() {
			t.Fatalf("replica %d stopped at boot:\n%s", index, r.logs())
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("replica %d did not answer within %s:\n%s", index, replicaBootTimeout, r.logs())
}

// fakeKubernetes is a cluster with one connected cell and the Argo workflows it was given.
// dir holds what a replica mounts: a kubeconfig and the service account.
type fakeKubernetes struct {
	dir     string
	address string
	// workflowLists counts the passes the replicas' step watchers made.
	workflowLists atomic.Int32
}

func newFakeKubernetes(t *testing.T, workflows ...map[string]any) *fakeKubernetes {
	t.Helper()
	cell := map[string]any{
		"apiVersion": "runtime.getloopscale.com/v1alpha1", "kind": "ClusterCredential",
		"metadata": map[string]any{"name": "cell-0", "namespace": "loop-runtime-system"},
		"spec":     map[string]any{"cellID": "cell-0"},
		"status":   map[string]any{"connected": true},
	}
	k := &fakeKubernetes{dir: t.TempDir()}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		list := func(kind string, items ...map[string]any) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"apiVersion": "v1", "kind": kind, "metadata": map[string]any{}, "items": items,
			})
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/workflows"):
			list("WorkflowList", workflows...)
			k.workflowLists.Add(1)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/clustercredentials"):
			list("ClusterCredentialList", cell)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/loop-runtime-system/secrets/loop-runtime-api-tokens":
			// The install writes it empty before the API starts, which stops without it (#1402).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"apiVersion": "v1", "kind": "Secret",
				"metadata": map[string]any{"name": "loop-runtime-api-tokens", "namespace": "loop-runtime-system"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"apiVersion": "v1", "kind": "Status", "status": "Failure", "reason": "NotFound", "code": http.StatusNotFound,
			})
		}
	}))
	t.Cleanup(srv.Close)

	k.address = srv.Listener.Addr().String()
	account := filepath.Join(k.dir, "serviceaccount")
	if err := os.Mkdir(account, 0o755); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		filepath.Join(account, "token"):     "test",
		filepath.Join(account, "namespace"): "loop-runtime-system",
		filepath.Join(account, "ca.crt"): string(pem.EncodeToMemory(
			&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})),
		filepath.Join(k.dir, "kubeconfig"): fmt.Sprintf(`apiVersion: v1
kind: Config
current-context: test
clusters: [{name: test, cluster: {server: %q, certificate-authority: /cluster/serviceaccount/ca.crt}}]
contexts: [{name: test, context: {cluster: test, user: test}}]
users: [{name: test, user: {token: test}}]
`, srv.URL),
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return k
}
