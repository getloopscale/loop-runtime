// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The files the owner writes in /etc/loopscale-prod/secrets, with values a leak would show.
var prodHostOwnerFiles = map[string]string{
	"origin-tls.crt":        "-----BEGIN CERTIFICATE-----\nowner-certificate-value\n-----END CERTIFICATE-----\n",
	"origin-tls.key":        "-----BEGIN PRIVATE KEY-----\nowner-key-value\n-----END PRIVATE KEY-----\n",
	"openai-judge-key":      "sk-owner-judge-value",
	"looprag-openai-key":    "sk-owner-looprag-value",
	"stripe-api-key":        "rk_test_owner-stripe-value",
	"stripe-webhook-secret": "whsec_owner-webhook-value",
}

type appliedList struct {
	Items []struct {
		Kind     string `json:"kind"`
		Type     string `json:"type"`
		Metadata struct {
			Name      string            `json:"name"`
			Namespace string            `json:"namespace"`
			Labels    map[string]string `json:"labels"`
		} `json:"metadata"`
		StringData map[string]string `json:"stringData"`
	} `json:"items"`
}

func (l appliedList) secret(t *testing.T, namespace, name string) map[string]string {
	t.Helper()
	for _, item := range l.Items {
		if item.Kind == "Secret" && item.Metadata.Namespace == namespace && item.Metadata.Name == name {
			return item.StringData
		}
	}
	t.Fatalf("no Secret %s/%s was applied", namespace, name)
	return nil
}

// ownerSecrets writes the secrets directory as install leaves it and the owner fills it.
func ownerSecrets(t *testing.T, h prodHost, files map[string]string) string {
	t.Helper()
	dir := h.path("etc/loopscale-prod/secrets")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, value := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func applied(t *testing.T, h prodHost) appliedList {
	t.Helper()
	var list appliedList
	if err := json.Unmarshal([]byte(h.stub.file("applied")), &list); err != nil {
		t.Fatalf("decode what kubectl was given: %v", err)
	}
	return list
}

func TestProdHostSecretsWritesEverySecretTheReleasesReadAndPrintsNoValue(t *testing.T) {
	h := newProdHost(t, nil)
	dir := ownerSecrets(t, h, prodHostOwnerFiles)

	out, err := h.run("secrets")
	if err != nil {
		t.Fatalf("secrets: %v\n%s", err, out)
	}
	list := applied(t, h)

	var manifest struct {
		Secrets []struct{ Namespace, Name string } `json:"secrets"`
	}
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(repoRoot(), "infra", "prod-host", "secrets.json"))), &manifest); err != nil {
		t.Fatal(err)
	}
	for _, s := range manifest.Secrets {
		list.secret(t, s.Namespace, s.Name)
	}
	for _, item := range list.Items {
		if item.Metadata.Labels["app.kubernetes.io/managed-by"] != "prod-host.sh" {
			t.Errorf("%s %s is not labelled managed-by prod-host.sh", item.Kind, item.Metadata.Name)
		}
	}

	tls := list.secret(t, "traefik", "origin-tls")
	if tls["tls.crt"] != prodHostOwnerFiles["origin-tls.crt"] || tls["tls.key"] != prodHostOwnerFiles["origin-tls.key"] {
		t.Error("origin-tls does not hold the owner's certificate and key as written")
	}
	if got := list.secret(t, "loop-runtime-data-plane", "looptrace")["openai-api-key"]; got != prodHostOwnerFiles["openai-judge-key"] {
		t.Error("looptrace's openai-api-key is not the owner's judge key")
	}

	// loop-console refuses to start in production without a Stripe key and the webhook's
	// signing secret, both the owner's.
	if got := list.secret(t, "loop-runtime-system", "loop-runtime-stripe-api-keys")["STRIPE_API_KEY"]; got != prodHostOwnerFiles["stripe-api-key"] {
		t.Error("loop-runtime-stripe-api-keys does not hold the owner's Stripe key")
	}
	if got := list.secret(t, "loop-runtime-system", "loop-runtime-stripe-webhook")["STRIPE_WEBHOOK_SECRET"]; got != prodHostOwnerFiles["stripe-webhook-secret"] {
		t.Error("loop-runtime-stripe-webhook does not hold the owner's webhook signing secret")
	}

	// One password per role, the same wherever it is read: the role's Secret, which the
	// database's operator sets the password from, and the DSN the client connects with.
	owner := list.secret(t, "loop-runtime-data-plane", "loop-runtime-owner-postgres-role")["password"]
	credentials := list.secret(t, "loop-runtime-system", "loop-runtime-db-credentials")
	if len(owner) != 64 || !strings.Contains(credentials["uri"], ":"+owner+"@") || credentials["password"] != owner {
		t.Error("loop-runtime-db-credentials does not connect with the owner role's password")
	}
	kratos := list.secret(t, "loop-runtime-data-plane", "kratos-postgres-role")["password"]
	if !strings.Contains(list.secret(t, "loop-runtime-auth", "ory-kratos-credentials")["dsn"], ":"+kratos+"@") {
		t.Error("ory-kratos-credentials does not connect with the kratos role's password")
	}
	trace := list.secret(t, "loop-runtime-data-plane", "looptrace")
	if trace["postgres-password"] != list.secret(t, "loop-runtime-data-plane", "looptrace-postgres-role")["password"] ||
		trace["worker-role-password"] != list.secret(t, "loop-runtime-data-plane", "looptrace-worker-postgres-role")["password"] {
		t.Error("looptrace's passwords are not its roles'")
	}
	// The console mints the Lens callers' keys with LoopTrace's platform-admin bootstrap.
	lens := list.secret(t, "loop-runtime-system", "loop-runtime-lens-admin-key")["LENS_PLATFORM_ADMIN_KEY"]
	if len(lens) != 64 || lens != trace["admin-bootstrap-token"] {
		t.Error("loop-runtime-lens-admin-key does not hold LoopTrace's platform-admin bootstrap")
	}

	// The public key the API trusts is the half of the private key loop-console signs with.
	private := list.secret(t, "loop-runtime-system", "loop-runtime-service-auth-ed25519")["private"]
	public := list.secret(t, "loop-runtime-system", "loop-runtime-service-auth-ed25519-pub")["current"]
	if !ed25519PairMatches(t, private, public) {
		t.Error("loop-runtime-service-auth-ed25519-pub is not the public half of the console's key")
	}

	info, err := os.Stat(filepath.Join(dir, "generated.json"))
	if err != nil {
		t.Fatalf("the generated values were not kept: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("generated.json has mode %o, want 600", info.Mode().Perm())
	}

	shown := out + h.stub.calls()
	for _, item := range list.Items {
		for key, value := range item.StringData {
			if len(value) >= 16 && strings.Contains(shown, value) {
				t.Errorf("secrets printed the value of %s/%s %s", item.Metadata.Namespace, item.Metadata.Name, key)
			}
		}
	}
}

func TestProdHostSecretsKeepsWhatItGeneratedAndTouchesNoOwnerFile(t *testing.T) {
	h := newProdHost(t, nil)
	dir := ownerSecrets(t, h, prodHostOwnerFiles)
	if out, err := h.run("secrets"); err != nil {
		t.Fatalf("first secrets: %v\n%s", err, out)
	}
	first := applied(t, h)
	generated := readFile(t, filepath.Join(dir, "generated.json"))

	if out, err := h.run("secrets"); err != nil {
		t.Fatalf("second secrets: %v\n%s", err, out)
	}
	second := applied(t, h)
	if readFile(t, filepath.Join(dir, "generated.json")) != generated {
		t.Error("a second run replaced the generated values: every role would get a new password")
	}
	if first.secret(t, "loop-runtime-system", "loop-runtime-db-credentials")["uri"] !=
		second.secret(t, "loop-runtime-system", "loop-runtime-db-credentials")["uri"] {
		t.Error("a second run applied another owner password")
	}
	for name, value := range prodHostOwnerFiles {
		if readFile(t, filepath.Join(dir, name)) != value {
			t.Errorf("secrets changed the owner's %s", name)
		}
	}
}

func TestProdHostSecretsRefusesAFileOthersCanRead(t *testing.T) {
	h := newProdHost(t, nil)
	dir := ownerSecrets(t, h, prodHostOwnerFiles)
	if err := os.Chmod(filepath.Join(dir, "origin-tls.key"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := h.run("secrets")
	if err == nil {
		t.Fatalf("secrets applied with origin-tls.key mode 644:\n%s", out)
	}
	if !strings.Contains(out, "origin-tls.key") {
		t.Errorf("the refusal does not name the file:\n%s", out)
	}
	assertNothingApplied(t, h, dir)
}

func TestProdHostSecretsRefusesADirectoryOthersCanList(t *testing.T) {
	h := newProdHost(t, nil)
	dir := ownerSecrets(t, h, prodHostOwnerFiles)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := h.run("secrets"); err == nil || !strings.Contains(out, "mode 700") {
		t.Fatalf("secrets with the directory mode 755: err = %v\n%s", err, out)
	}
	assertNothingApplied(t, h, dir)
}

func TestProdHostSecretsNamesTheOwnerFilesThatAreMissing(t *testing.T) {
	h := newProdHost(t, nil)
	dir := ownerSecrets(t, h, map[string]string{"openai-judge-key": prodHostOwnerFiles["openai-judge-key"]})
	out, err := h.run("secrets")
	if err == nil {
		t.Fatalf("secrets applied without the Origin CA certificate:\n%s", out)
	}
	for _, name := range []string{"origin-tls.crt", "origin-tls.key"} {
		if !strings.Contains(out, name) {
			t.Errorf("the refusal does not name %s:\n%s", name, out)
		}
	}
	if strings.Contains(out, prodHostOwnerFiles["openai-judge-key"]) {
		t.Error("the refusal printed the judge key")
	}
	assertNothingApplied(t, h, dir)
}

// assertNothingApplied fails when a refused run gave kubectl a Secret or generated a value.
func assertNothingApplied(t *testing.T, h prodHost, dir string) {
	t.Helper()
	if strings.TrimSpace(h.stub.file("applied")) != "" {
		t.Error("a refused run still applied Secrets")
	}
	if _, err := os.Stat(filepath.Join(dir, "generated.json")); err == nil {
		t.Error("a refused run generated values")
	}
}

// ed25519PairMatches reports whether public is the key of private, both as the API and
// loop-console read them: base64 of the seed and public key, and of the public key.
func ed25519PairMatches(t *testing.T, private, public string) bool {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(private)
	if err != nil || len(raw) != ed25519.SeedSize+ed25519.PublicKeySize {
		t.Fatalf("the private key is not base64 of a seed and a public key (%d bytes, %v)", len(raw), err)
	}
	pub, err := base64.StdEncoding.DecodeString(public)
	if err != nil {
		t.Fatalf("the public key is not base64: %v", err)
	}
	derived := ed25519.NewKeyFromSeed(raw[:ed25519.SeedSize]).Public().(ed25519.PublicKey)
	return bytes.Equal(derived, pub) && bytes.Equal(raw[ed25519.SeedSize:], pub)
}

// A one-line value with a newline or a space at either end, as `echo` or an editor leaves it,
// would reach the Secret and be refused by whoever reads it (Stripe refuses such a key). It is
// refused here, naming the file and never the value. A multi-line PEM may end with a newline.
func TestProdHostSecretsRefusesAOneLineValueWithSurroundingWhitespace(t *testing.T) {
	for name, value := range map[string]string{
		"trailing newline": "rk_test_owner-stripe-value\n",
		"trailing CRLF":    "rk_test_owner-stripe-value\r\n",
		"trailing space":   "rk_test_owner-stripe-value ",
		"leading space":    " rk_test_owner-stripe-value",
	} {
		t.Run(name, func(t *testing.T) {
			h := newProdHost(t, nil)
			files := maps.Clone(prodHostOwnerFiles)
			files["stripe-api-key"] = value
			dir := ownerSecrets(t, h, files)
			out, err := h.run("secrets")
			if err == nil {
				t.Fatalf("secrets applied a key with surrounding whitespace:\n%s", out)
			}
			if !strings.Contains(out, "stripe-api-key") || !strings.Contains(out, "whitespace") {
				t.Errorf("the refusal does not name the file and the cause:\n%s", out)
			}
			if strings.Contains(out, "rk_test_owner-stripe-value") {
				t.Error("the refusal printed the value")
			}
			assertNothingApplied(t, h, dir)
		})
	}
	t.Run("PEM ending in a newline", func(t *testing.T) {
		h := newProdHost(t, nil)
		files := maps.Clone(prodHostOwnerFiles)
		files["origin-tls.crt"] += "\n"
		ownerSecrets(t, h, files)
		if out, err := h.run("secrets"); err != nil {
			t.Fatalf("secrets refused a PEM certificate ending in a newline: %v\n%s", err, out)
		}
	})
}
