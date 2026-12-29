// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"bufio"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// prod-host is the first production (#1910): one k3s node behind Cloudflare, with the
// control plane, the console and LoopTrace, and no delivery plane (#1912).

const prodHost = "prod-host"

// The releases that build or deliver apps: none of them may run where nothing is delivered.
var deliveryReleases = []string{
	"gitea", "gitea-redis", "gitea-storage", "argocd", "smoke-test",
	"loop-runtime-tenant-operator", "loop-runtime-app-operator",
	"loop-runtime-preview-operator", "loop-runtime-platform-operator",
}

func TestProdHostInstallsNoDeliveryPlane(t *testing.T) {
	for _, release := range deliveryReleases {
		if installsRelease(t, "core.helmfile.yaml.gotmpl", prodHost, release) {
			t.Errorf("core installs %s in prod-host, which delivers no app", release)
		}
	}
}

func TestAnEnvironmentWithoutADeliveryPlaneInstallsNoBuildClusterAndNoCell(t *testing.T) {
	checked := 0
	for _, env := range helmfileEnvironments(t) {
		if hasDeliveryPlane(t, env) {
			continue
		}
		checked++
		for _, helmfile := range []string{"build.helmfile.yaml.gotmpl", "cell.helmfile.yaml.gotmpl"} {
			// helmfile exits 3 on a state with no release unless told that is expected.
			out, stderr, err := helmfileRunResult(t, environmentOutputs(env),
				"--allow-no-matching-release", "-f", "infra/helmfile/"+helmfile, "-e", env, "list", "--output=json")
			if err != nil {
				t.Fatalf("helmfile list of %s for %s: %v\n%s", helmfile, env, err, truncate(stderr, 1500))
			}
			if strings.TrimSpace(out) != "" {
				// The cell operator is in admission-policies; Gitea's and Argo CD's agents are
				// releases of these two helmfiles too.
				t.Errorf("%s declares releases in %s, which has no build cluster and no cell: %s", helmfile, env, truncate(out, 500))
			}
			if !strings.Contains(stderr, "no releases found") {
				t.Errorf("%s for %s: helmfile did not report an empty state: %s", helmfile, env, truncate(stderr, 500))
			}
		}
	}
	if checked == 0 {
		t.Error("no environment is without a delivery plane, so this test judged nothing")
	}
}

// The install syncs the releases infra/prod-host/core-selectors.txt names. Each must be one
// prod-host installs, and each release one of them needs must be named too: helmfile refuses
// a selected release whose need is not selected.
func TestProdHostSelectsEveryReleaseItNeeds(t *testing.T) {
	selected := prodHostSelectors(t)
	built := builtReleases(t, environmentOutputs(prodHost), "core.helmfile.yaml.gotmpl", prodHost)
	byName := map[string]builtRelease{}
	for _, r := range built {
		byName[r.Name] = r
	}
	for _, name := range selected {
		r, ok := byName[name]
		if !ok {
			t.Errorf("core-selectors.txt names %s, which core does not declare", name)
			continue
		}
		if r.Installed != nil && !*r.Installed {
			t.Errorf("core-selectors.txt names %s, which prod-host does not install", name)
		}
		for _, need := range r.Needs {
			if !slices.ContainsFunc(selected, func(s string) bool { return needed(need, byName[s]) }) {
				t.Errorf("%s needs %s, which core-selectors.txt does not name", name, need)
			}
		}
	}
	for _, name := range selected {
		if slices.Contains(deliveryReleases, name) {
			t.Errorf("core-selectors.txt names %s, a release of the delivery plane", name)
		}
	}
}

func prodHostSelectors(t *testing.T) []string {
	t.Helper()
	f, err := os.Open(filepath.Join(repoRoot(t), "infra", "prod-host", "core-selectors.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var names []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			names = append(names, line)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if len(names) == 0 {
		t.Fatal("core-selectors.txt names no release")
	}
	return names
}

// Cloudflare alone reaches prod-host: Traefik binds the host's 443, serves the Origin CA
// certificate, and completes no handshake without Cloudflare's origin-pull client
// certificate, whose CA is versioned with its checksum.
func TestProdHostAcceptsOnlyCloudflare(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, "traefik", environmentOutputs(prodHost)...)

	if dig(values, "hostNetwork") != true {
		t.Errorf("hostNetwork = %v, want true: the host has no load balancer", dig(values, "hostNetwork"))
	}
	if got := dig(values, "ports", "websecure", "port"); got != 443 {
		t.Errorf("ports.websecure.port = %v, want 443", got)
	}
	for _, port := range []string{"web", "traefik", "metrics"} {
		if got := dig(values, "ports", port, "hostIP"); got != "127.0.0.1" {
			t.Errorf("ports.%s.hostIP = %v, want 127.0.0.1: only 443 serves the network", port, got)
		}
	}
	if got := dig(values, "service", "enabled"); got != false {
		t.Errorf("service.enabled = %v, want false", got)
	}

	if got := dig(values, "tlsOptions", "default", "clientAuth", "clientAuthType"); got != "RequireAndVerifyClientCert" {
		t.Errorf("tlsOptions.default.clientAuth.clientAuthType = %v, want RequireAndVerifyClientCert", got)
	}
	if got := dig(values, "tlsOptions", "default", "clientAuth", "secretNames"); !slices.Equal(anyStrings(got), []string{"cloudflare-origin-pull-ca"}) {
		t.Errorf("tlsOptions.default.clientAuth.secretNames = %v, want [cloudflare-origin-pull-ca]", got)
	}
	if got := dig(values, "tlsOptions", "default", "sniStrict"); got != true {
		t.Errorf("tlsOptions.default.sniStrict = %v, want true", got)
	}
	if got := dig(values, "tlsStore", "default", "defaultCertificate", "secretName"); got != "origin-tls" {
		t.Errorf("tlsStore.default.defaultCertificate.secretName = %v, want origin-tls", got)
	}

	ca := originPullCA(t)
	var rendered any
	objects, _ := dig(values, "extraObjects").([]any)
	for _, o := range objects {
		if dig(o, "kind") == "Secret" && dig(o, "metadata", "name") == "cloudflare-origin-pull-ca" {
			rendered = dig(o, "stringData", "ca.crt")
		}
	}
	if rendered != string(ca) {
		t.Error("the cloudflare-origin-pull-ca Secret does not hold infra/prod-host/cloudflare-origin-pull-ca.pem")
	}

	trusted := anyStrings(dig(values, "ports", "websecure", "forwardedHeaders", "trustedIPs"))
	if want := cloudflareRanges(t); !slices.Equal(sorted(trusted), sorted(want)) {
		t.Errorf("websecure trusts forwarded headers from %v, want the firewall's Cloudflare ranges %v", trusted, want)
	}
}

// originPullCA reads the versioned CA and fails unless it matches its checksum and is
// Cloudflare's origin-pull certificate authority.
func originPullCA(t *testing.T) []byte {
	t.Helper()
	dir := filepath.Join(repoRoot(t), "infra", "prod-host")
	ca, err := os.ReadFile(filepath.Join(dir, "cloudflare-origin-pull-ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	sum, err := os.ReadFile(filepath.Join(dir, "cloudflare-origin-pull-ca.pem.sha256"))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(ca)
	if want, _, _ := strings.Cut(string(sum), " "); hex.EncodeToString(digest[:]) != want {
		t.Fatalf("cloudflare-origin-pull-ca.pem has sha256 %x, its checksum file says %s", digest, want)
	}
	block, _ := pem.Decode(ca)
	if block == nil {
		t.Fatal("cloudflare-origin-pull-ca.pem holds no PEM block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !cert.IsCA || cert.Subject.CommonName != "origin-pull.cloudflare.net" {
		t.Fatalf("cloudflare-origin-pull-ca.pem is %q (CA %v), want the CA origin-pull.cloudflare.net", cert.Subject.CommonName, cert.IsCA)
	}
	return ca
}

func cloudflareRanges(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "prod-host", "cloudflare-ips.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var ranges []string
	for _, line := range strings.Split(string(raw), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			ranges = append(ranges, line)
		}
	}
	return ranges
}

// A judge key with no workspace list may be spent by no workspace, and one with a list only
// by those (loop-trace#114). An environment that hands LoopTrace a key names who may use it.
func TestEveryJudgeKeyIsBoundToWorkspaces(t *testing.T) {
	checked := false
	for _, env := range helmfileEnvironments(t) {
		if !installsRelease(t, "core.helmfile.yaml.gotmpl", env, "looptrace") {
			continue
		}
		values := helmfileValues(t, "core.helmfile.yaml.gotmpl", env, "looptrace", environmentOutputs(env)...)
		for _, key := range unboundJudgeKeys(values) {
			t.Errorf("%s: looptrace gets %s and no %s_WORKSPACES", env, key, key)
		}
		if env == prodHost {
			checked = true
		}
	}
	if !checked {
		t.Error("prod-host's looptrace was not checked, and it is the one with a judge key")
	}
}

func TestUnboundJudgeKeysNamesAKeyWithoutItsWorkspaces(t *testing.T) {
	values := map[string]any{
		"env": map[string]any{
			"LOOPTRACE_JUDGE_KEY_BOUND_WORKSPACES": "factory",
			"LOOPTRACE_JUDGE_KEY_EMPTY_WORKSPACES": "",
			"LOOPTRACE_JUDGE_KEY_PLAIN":            "inline",
		},
		"secretEnv": []any{
			map[string]any{"name": "LOOPTRACE_JUDGE_KEY_BOUND", "key": "a"},
			map[string]any{"name": "LOOPTRACE_JUDGE_KEY_EMPTY", "key": "b"},
			map[string]any{"name": "LOOPTRACE_JUDGE_API_KEY", "key": "c"},
		},
	}
	if got, want := unboundJudgeKeys(values), []string{"LOOPTRACE_JUDGE_KEY_EMPTY", "LOOPTRACE_JUDGE_KEY_PLAIN"}; !slices.Equal(got, want) {
		t.Errorf("unboundJudgeKeys = %v, want %v", got, want)
	}
}

var judgeKeyVariable = regexp.MustCompile(`^LOOPTRACE_JUDGE_KEY_[A-Z0-9_]+$`)

// unboundJudgeKeys lists the judge keys a data-plane release sets, in env or secretEnv,
// whose _WORKSPACES variable is missing or empty.
func unboundJudgeKeys(values map[string]any) []string {
	env, _ := dig(values, "env").(map[string]any)
	var names []string
	for name := range env {
		names = append(names, name)
	}
	secretEnv, _ := dig(values, "secretEnv").([]any)
	for _, entry := range secretEnv {
		if name, ok := dig(entry, "name").(string); ok {
			names = append(names, name)
		}
	}
	var unbound []string
	for _, name := range names {
		if !judgeKeyVariable.MatchString(name) || strings.HasSuffix(name, "_WORKSPACES") {
			continue
		}
		if workspaces, _ := env[name+"_WORKSPACES"].(string); strings.TrimSpace(workspaces) == "" {
			unbound = append(unbound, name)
		}
	}
	sort.Strings(unbound)
	return unbound
}

// The operator's account asks for its second factor on every session once it has one, and
// nobody can register: the accounts are created at install.
func TestProdHostKratosRequiresTheSecondFactor(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, "ory-kratos", environmentOutputs(prodHost)...)
	config := dig(values, "kratos", "config")
	for _, c := range []struct {
		path []any
		want any
	}{
		{[]any{"session", "whoami", "required_aal"}, "highest_available"},
		{[]any{"selfservice", "flows", "settings", "required_aal"}, "highest_available"},
		{[]any{"selfservice", "methods", "totp", "enabled"}, true},
		{[]any{"selfservice", "methods", "lookup_secret", "enabled"}, true},
		{[]any{"selfservice", "methods", "oidc", "enabled"}, false},
		{[]any{"selfservice", "flows", "registration", "enabled"}, false},
	} {
		if got := dig(config, c.path...); got != c.want {
			t.Errorf("kratos.config.%v = %v, want %v", c.path, got, c.want)
		}
	}
}

// One node and no metrics-server: nothing scales on CPU, so every data-plane service runs a
// fixed replica count.
func TestProdHostScalesNothingOnMetrics(t *testing.T) {
	for _, svc := range environmentStrings(t, prodHost, "dataPlane", "services") {
		values := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, svc, environmentOutputs(prodHost)...)
		if got := dig(values, "autoscaling", "enabled"); got == true {
			t.Errorf("%s: autoscaling.enabled = true, and prod-host has no metrics-server", svc)
		}
	}
}

// Every platform image prod-host runs names its digest, and so does its PostgreSQL.
func TestProdHostPinsItsImagesByDigest(t *testing.T) {
	file := environmentFile(t, prodHost)
	tags, _ := dig(file, "platformImages", "tags").(map[string]any)
	// TODO(#1912): loopruntime-api is pinned once the first develop build that runs without a
	// delivery plane is published; until then the install does not start (step 3).
	pending := map[string]bool{"loopruntime-api": true}
	for name, tag := range tags {
		if s, _ := tag.(string); !strings.Contains(s, "@sha256:") && !pending[name] {
			t.Errorf("platformImages.tags.%s = %q, want a tag with its @sha256 digest", name, s)
		}
	}
	if image, _ := dig(file, "platformPostgres", "image").(string); !strings.Contains(image, "@sha256:") {
		t.Errorf("platformPostgres.image = %q, want its @sha256 digest", image)
	}
}

func environmentStrings(t *testing.T, env string, path ...any) []string {
	t.Helper()
	got := anyStrings(dig(environmentFile(t, env), path...))
	if len(got) == 0 {
		t.Fatalf("environments/%s.yaml: %v is empty", env, path)
	}
	return got
}

func anyStrings(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func sorted(in []string) []string {
	out := slices.Clone(in)
	sort.Strings(out)
	return out
}

// platform-postgres archives to the production account's bucket with the session
// backup-credentials.sh renews, under the only prefix the session may write, and deletes
// nothing: the bucket's Object Lock and lifecycle keep the window.
func TestProdHostBacksUpWithTheRenewedSession(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, "platform-postgres", environmentOutputs(prodHost)...)
	for key, want := range map[string]any{
		"bucket":            "loop-runtime-prod-host-postgres-backups-303316376572",
		"path":              "platform-postgres",
		"region":            "us-east-1",
		"credentialsSecret": "platform-postgres-backup-credentials",
		"retention":         "",
	} {
		if got := dig(values, "backup", key); got != want {
			t.Errorf("backup.%s = %v, want %v", key, got, want)
		}
	}
	if got := dig(values, "backup", "roleArn"); got != nil && got != "" {
		t.Errorf("backup.roleArn = %v, and prod-host has no role to assume", got)
	}
}

// Nothing prod-host syncs asks for a certificate an issuer here would have to sign, or for a
// CRD the host does not install: the public hosts serve the Origin CA certificate, and there
// is no Prometheus Operator.
func TestProdHostAPIHasNoRouteOrScrapeOfItsOwn(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, "loop-runtime-api", environmentOutputs(prodHost)...)
	if got := dig(values, "ingressRoute", "enabled"); got != false {
		t.Errorf("ingressRoute.enabled = %v, want false: public-routes serves the API on the app host", got)
	}
	if got := dig(values, "metrics", "serviceMonitor", "enabled"); got != false {
		t.Errorf("metrics.serviceMonitor.enabled = %v, want false: prod-host has no Prometheus Operator", got)
	}
}
