// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// The ECR login the fake ECR hands out. No test output may carry it or the session.
const (
	registryTestPassword = "ecr-password-of-the-test"
	registryTestHost     = "303316376572.dkr.ecr.us-east-1.amazonaws.com"
)

// fakeECR answers GetAuthorizationToken as ECR does, after checking the request's SigV4
// signature against the stub helper's session, so a wrong signature fails like on AWS.
type fakeECR struct {
	t       *testing.T
	server  *httptest.Server
	expires time.Time
	refuse  string // an error code ECR answers with, such as ExpiredTokenException
	calls   int
}

func newFakeECR(t *testing.T) *fakeECR {
	f := &fakeECR{t: t, expires: time.Now().Add(12 * time.Hour)}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeECR) serve(w http.ResponseWriter, r *http.Request) {
	f.calls++
	body, _ := io.ReadAll(r.Body)
	if r.Header.Get("X-Amz-Target") != "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken" {
		http.Error(w, `{"__type":"UnknownOperationException"}`, http.StatusBadRequest)
		return
	}
	if r.Header.Get("X-Amz-Security-Token") != backupTestSession || !validSigV4(r, body) || !sdkAgrees(r, body) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"__type":"InvalidSignatureException","message":"The request signature we calculated does not match"}`))
		return
	}
	if f.refuse != "" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"__type":%q,"message":"The security token included in the request is expired"}`, f.refuse)
		return
	}
	token := base64.StdEncoding.EncodeToString([]byte("AWS:" + registryTestPassword))
	_ = json.NewEncoder(w).Encode(map[string]any{"authorizationData": []map[string]any{{
		"authorizationToken": token, "expiresAt": float64(f.expires.Unix()), "proxyEndpoint": "https://" + registryTestHost,
	}}})
}

// validSigV4 recomputes the signature of a POST / with the headers the request says it signed.
func validSigV4(r *http.Request, body []byte) bool {
	auth := r.Header.Get("Authorization")
	var credential, signed, signature string
	for _, part := range strings.Split(strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 "), ", ") {
		k, v, _ := strings.Cut(part, "=")
		switch k {
		case "Credential":
			credential = v
		case "SignedHeaders":
			signed = v
		case "Signature":
			signature = v
		}
	}
	scope := strings.SplitN(credential, "/", 2)
	if len(scope) != 2 || scope[0] != backupTestKeyID || !strings.HasSuffix(scope[1], "/us-east-1/ecr/aws4_request") {
		return false
	}
	names := strings.Split(signed, ";")
	if !sort.StringsAreSorted(names) {
		return false
	}
	for _, need := range []string{"host", "x-amz-date", "x-amz-security-token", "x-amz-target"} {
		if !strings.Contains(";"+signed+";", ";"+need+";") {
			return false
		}
	}
	var lines []string
	for _, n := range names {
		v := r.Header.Get(n)
		if n == "host" {
			v = r.Host
		}
		lines = append(lines, n+":"+v)
	}
	sum := sha256.Sum256(body)
	canonical := strings.Join([]string{"POST", "/", "", strings.Join(lines, "\n"), "", signed, hex.EncodeToString(sum[:])}, "\n")
	stamp := r.Header.Get("X-Amz-Date")
	day := strings.SplitN(scope[1], "/", 2)[0]
	csum := sha256.Sum256([]byte(canonical))
	toSign := strings.Join([]string{"AWS4-HMAC-SHA256", stamp, scope[1], hex.EncodeToString(csum[:])}, "\n")
	mac := func(key []byte, text string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(text))
		return h.Sum(nil)
	}
	key := mac(mac(mac(mac([]byte("AWS4"+backupTestSecret), day), "us-east-1"), "ecr"), "aws4_request")
	return hmac.Equal([]byte(hex.EncodeToString(mac(key, toSign))), []byte(signature))
}

// sdkAgrees signs the same request with the AWS SDK's own SigV4 signer and compares, so the
// script's signer is checked against an implementation other than this file's.
func sdkAgrees(r *http.Request, body []byte) bool {
	stamp, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	if err != nil {
		return false
	}
	// No body on the copy: the payload hash is given, and the script does not sign
	// Content-Length, which the SDK signs when the request carries one.
	again, _ := http.NewRequest(http.MethodPost, "http://"+r.Host+"/", nil)
	again.Header.Set("Content-Type", r.Header.Get("Content-Type"))
	again.Header.Set("X-Amz-Target", r.Header.Get("X-Amz-Target"))
	sum := sha256.Sum256(body)
	creds := aws.Credentials{AccessKeyID: backupTestKeyID, SecretAccessKey: backupTestSecret, SessionToken: backupTestSession}
	if err := v4.NewSigner().SignHTTP(context.Background(), creds, again, hex.EncodeToString(sum[:]), "ecr", "us-east-1", stamp); err != nil {
		return false
	}
	return again.Header.Get("Authorization") == r.Header.Get("Authorization")
}

type registryHost struct {
	backupHost
	ecr *fakeECR
}

func newRegistryHost(t *testing.T) registryHost {
	t.Helper()
	h := registryHost{backupHost: newBackupHost(t), ecr: newFakeECR(t)}
	h.ready(t)
	config := "TRUST_ANCHOR_ARN=arn:aws:rolesanywhere:us-east-1:303316376572:trust-anchor/a\n" +
		"PROFILE_ARN=arn:aws:rolesanywhere:us-east-1:303316376572:profile/r\n" +
		"ROLE_ARN=arn:aws:iam::303316376572:role/loopscale/loop-runtime-prod-host/loop-runtime-prod-host-registry-reader\n" +
		"REGISTRY=" + registryTestHost + "\nSECRET_NAMESPACES=\"loop-runtime-system loop-runtime-data-plane\"\nSECRET_NAME=ecr-pull\n"
	if err := os.WriteFile(h.path("etc/loopscale-prod/registry-credentials.env"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h registryHost) refresh() (string, error) {
	h.stub.t.Helper()
	cmd := exec.Command("bash", filepath.Join("infra", "prod-host", "registry-credentials.sh"), "refresh")
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(h.stub.dir, "bin")+":"+os.Getenv("PATH"), "STUB="+h.stub.dir,
		"HOST_ROOT="+h.root, "ECR_ENDPOINT="+h.ecr.server.URL+"/")
	out, err := cmd.CombinedOutput()
	for _, value := range []string{backupTestSecret, backupTestSession, registryTestPassword, base64.StdEncoding.EncodeToString([]byte("AWS:" + registryTestPassword))} {
		if strings.Contains(string(out), value) {
			h.stub.t.Errorf("registry-credentials.sh printed a credential:\n%s", out)
		}
	}
	return string(out), err
}

func requireOpenSSL(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl is not installed")
	}
}

func TestRegistryRefreshWritesTheECRLoginToThePullSecret(t *testing.T) {
	requireOpenSSL(t)
	h := newRegistryHost(t)
	out, err := h.refresh()
	if err != nil {
		t.Fatalf("refresh: %v\n%s", err, out)
	}
	// One login, the same Secret in each namespace whose pods pull from ECR: the console's in
	// loop-runtime-system and the data-plane services' in loop-runtime-data-plane.
	var list struct {
		Kind  string `json:"kind"`
		Items []struct {
			Kind     string `json:"kind"`
			Type     string `json:"type"`
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Data map[string]string `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(h.stub.file("applied")), &list); err != nil || list.Kind != "List" {
		t.Fatalf("kubectl was not given a List of Secrets: %v", err)
	}
	namespaces := []string{}
	for _, secret := range list.Items {
		namespaces = append(namespaces, secret.Metadata.Namespace)
		if secret.Kind != "Secret" || secret.Type != "kubernetes.io/dockerconfigjson" || secret.Metadata.Name != "ecr-pull" {
			t.Fatalf("applied %s of type %s %s/%s", secret.Kind, secret.Type, secret.Metadata.Namespace, secret.Metadata.Name)
		}
		raw, _ := base64.StdEncoding.DecodeString(secret.Data[".dockerconfigjson"])
		var config struct {
			Auths map[string]struct {
				Auth string `json:"auth"`
			} `json:"auths"`
		}
		if err := json.Unmarshal(raw, &config); err != nil {
			t.Fatalf("%s: .dockerconfigjson is not a Docker config: %v", secret.Metadata.Namespace, err)
		}
		auth, _ := base64.StdEncoding.DecodeString(config.Auths[registryTestHost].Auth)
		if string(auth) != "AWS:"+registryTestPassword || len(config.Auths) != 1 {
			t.Errorf("%s: the Docker config must hold ECR's login for %s alone", secret.Metadata.Namespace, registryTestHost)
		}
	}
	if want := []string{"loop-runtime-system", "loop-runtime-data-plane"}; !slices.Equal(namespaces, want) {
		t.Errorf("the pull Secret went to %v, want %v", namespaces, want)
	}
	if got := h.ecr.calls; got != 1 {
		t.Errorf("ECR was asked for %d logins, want one for every namespace", got)
	}
	calls := h.stub.calls()
	if !strings.Contains(calls, "--role-arn arn:aws:iam::303316376572:role/loopscale/loop-runtime-prod-host/loop-runtime-prod-host-registry-reader") || !strings.Contains(calls, "--session-duration 3600") {
		t.Errorf("the helper must buy a one hour session for the reader role:\n%s", calls)
	}
	_ = filepath.Walk(h.root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			if b, _ := os.ReadFile(p); strings.Contains(string(b), registryTestPassword) || strings.Contains(string(b), backupTestSession) {
				t.Errorf("%s holds a credential", p)
			}
		}
		return nil
	})
}

func TestRegistryRefreshTwiceAppliesTheSameSecret(t *testing.T) {
	requireOpenSSL(t)
	h := newRegistryHost(t)
	if out, err := h.refresh(); err != nil {
		t.Fatalf("first refresh: %v\n%s", err, out)
	}
	first := h.stub.file("applied")
	if out, err := h.refresh(); err != nil {
		t.Fatalf("second refresh: %v\n%s", err, out)
	}
	if second := h.stub.file("applied"); second != first {
		t.Errorf("a second refresh with the same login applied another Secret:\n%s\nthen:\n%s", first, second)
	}
}

// Each failure stops before kubectl, so the pods keep pulling with the login they had.
func TestRegistryRefreshLeavesTheSecretOnAnyFailure(t *testing.T) {
	requireOpenSSL(t)
	cases := map[string]func(t *testing.T, h registryHost){
		"the helper refuses the certificate": func(t *testing.T, h registryHost) {
			if err := os.WriteFile(filepath.Join(h.stub.dir, "helper-fails"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"the client key is unreadable": func(t *testing.T, h registryHost) {
			if err := os.Remove(h.path("etc/loopscale-prod/backup-pki/client.key")); err != nil {
				t.Fatal(err)
			}
		},
		"ECR refuses an expired session": func(t *testing.T, h registryHost) { h.ecr.refuse = "ExpiredTokenException" },
		"ECR hands out a login that ends within the hour": func(t *testing.T, h registryHost) {
			h.ecr.expires = time.Now().Add(10 * time.Minute)
		},
		"the helper returns an incomplete session": func(t *testing.T, h registryHost) {
			if err := os.WriteFile(filepath.Join(h.stub.dir, "session"), []byte(`{"Version":1,"AccessKeyId":"`+backupTestKeyID+`"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			h := newRegistryHost(t)
			breakIt(t, h)
			out, err := h.refresh()
			if err == nil {
				t.Fatalf("refresh succeeded:\n%s", out)
			}
			if !strings.Contains(out, "left as it was") && !strings.Contains(out, "client key pair") {
				t.Errorf("the failure must say the Secret was kept or name the missing key:\n%s", out)
			}
			if applied := h.stub.file("applied"); applied != "" {
				t.Errorf("a failed refresh reached kubectl: %s", applied)
			}
		})
	}
}

// install-timer puts the versioned ARNs in place, so nothing on the host is written by hand.
func TestRegistryInstallTimerInstallsTheVersionedConfig(t *testing.T) {
	h := newBackupHost(t)
	cmd := exec.Command("bash", filepath.Join("infra", "prod-host", "registry-credentials.sh"), "install-timer")
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(h.stub.dir, "bin")+":"+os.Getenv("PATH"), "STUB="+h.stub.dir, "HOST_ROOT="+h.root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install-timer: %v\n%s", err, out)
	}
	want, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "prod-host", "registry-credentials.env"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(h.path("etc/loopscale-prod/registry-credentials.env"))
	if err != nil || string(got) != string(want) {
		t.Fatalf("installed config differs from infra/prod-host/registry-credentials.env: %v", err)
	}
	for _, key := range []string{"TRUST_ANCHOR_ARN=arn:aws:rolesanywhere:", "PROFILE_ARN=arn:aws:rolesanywhere:", "ROLE_ARN=arn:aws:iam::", "REGISTRY=303316376572.dkr.ecr.us-east-1.amazonaws.com", `SECRET_NAMESPACES="loop-runtime-system loop-runtime-data-plane"`, "SECRET_NAME=ecr-pull"} {
		if !strings.Contains(string(got), "\n"+key) {
			t.Errorf("the config sets no %s", key)
		}
	}
	if !strings.Contains(h.stub.calls(), "loopscale-prod-registry-credentials.timer") {
		t.Errorf("the timer was not enabled:\n%s", h.stub.calls())
	}
}
