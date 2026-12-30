// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"bufio"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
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
	for name, tag := range tags {
		if s, _ := tag.(string); !strings.Contains(s, "@sha256:") {
			t.Errorf("platformImages.tags.%s = %q, want a tag with its @sha256 digest", name, s)
		}
	}
	if image, _ := dig(file, "platformPostgres", "image").(string); !strings.Contains(image, "@sha256:") {
		t.Errorf("platformPostgres.image = %q, want its @sha256 digest", image)
	}
}

// The console's images are private, so prod-host pulls them from its own ECR (#1910): the
// publish workflow copies them there by digest and infra/prod-host/registry-credentials.sh
// keeps the ecr-pull Secret fresh. Every other image stays on the public registry.
func TestProdHostPullsTheConsoleImagesFromItsECR(t *testing.T) {
	const ecr = "303316376572.dkr.ecr.us-east-1.amazonaws.com/loop-runtime-prod-host"
	for _, release := range []string{"loop-console", "loop-console-dashboard"} {
		values := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, release, environmentOutputs(prodHost)...)
		if got, _ := dig(values, "global", "registry").(string); got != ecr {
			t.Errorf("%s: global.registry = %q, want %q", release, got, ecr)
		}
		secrets := []string{}
		for _, path := range [][]any{{"global", "imagePullSecrets"}, {"imagePullSecrets"}} {
			list, _ := dig(values, path...).([]any)
			for _, item := range list {
				if m, ok := item.(map[string]any); ok {
					if name, ok := m["name"].(string); ok {
						secrets = append(secrets, name)
					}
				}
			}
		}
		if !slices.Contains(secrets, "ecr-pull") {
			t.Errorf("%s: pull Secrets %v, want ecr-pull", release, secrets)
		}
	}
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, "loop-runtime-api", environmentOutputs(prodHost)...)
	if got, _ := dig(values, "global", "registry").(string); strings.Contains(got, "ecr") {
		t.Errorf("loop-runtime-api: global.registry = %q, want the public registry", got)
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

// Where prod-host's clients find the authority of platform-postgres's server certificate:
// the ConfigMap trust-manager writes into their namespaces.
const (
	prodHostPostgresCAConfigMap = "platform-postgres-ca"
	prodHostPostgresCAPath      = "/etc/postgres-ca/ca.crt"
	prodHostPostgresHost        = "platform-postgres-rw.loop-runtime-data-plane.svc.cluster.local"
)

// The namespaces of platform-postgres's clients outside its own: the API and the console, and
// Kratos and Hydra.
var prodHostPostgresClientNamespaces = []string{"loop-runtime-auth", "loop-runtime-system"}

var postgresURL = regexp.MustCompile(`postgres(?:ql)?://[^\s"]+`)

// Every client of platform-postgres checks the server's certificate and name: a DSN with any
// other sslmode, or without the authority's file, is refused.
func TestProdHostPostgresDSNsVerifyTheServer(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "prod-host", "secrets.json"))
	if err != nil {
		t.Fatal(err)
	}
	dsns := postgresURL.FindAllString(string(raw), -1)
	if len(dsns) == 0 {
		t.Fatal("secrets.json holds no PostgreSQL DSN, so this test judged nothing")
	}
	for _, dsn := range dsns {
		if problem := unverifiedDSN(dsn); problem != "" {
			t.Errorf("%s: %s", strings.SplitN(dsn, "@", 2)[len(strings.SplitN(dsn, "@", 2))-1], problem)
		}
	}
}

func TestUnverifiedDSNRefusesEveryOtherMode(t *testing.T) {
	ok := "postgresql://u:p@" + prodHostPostgresHost + ":5432/db?sslmode=verify-full&sslrootcert=" + prodHostPostgresCAPath
	if got := unverifiedDSN(ok); got != "" {
		t.Errorf("unverifiedDSN(verify-full) = %q, want none", got)
	}
	for _, dsn := range []string{
		"postgresql://u:p@" + prodHostPostgresHost + ":5432/db?sslmode=require&sslrootcert=" + prodHostPostgresCAPath,
		"postgresql://u:p@" + prodHostPostgresHost + ":5432/db?sslmode=verify-ca&sslrootcert=" + prodHostPostgresCAPath,
		"postgresql://u:p@" + prodHostPostgresHost + ":5432/db?sslrootcert=" + prodHostPostgresCAPath,
		"postgresql://u:p@" + prodHostPostgresHost + ":5432/db?sslmode=verify-full",
		"postgresql://u:p@" + prodHostPostgresHost + ":5432/db?sslmode=verify-full&sslmode=disable&sslrootcert=" + prodHostPostgresCAPath,
	} {
		if unverifiedDSN(dsn) == "" {
			t.Errorf("unverifiedDSN accepted %s", dsn)
		}
	}
}

// unverifiedDSN says why a DSN does not verify platform-postgres's server, or "" when it does.
func unverifiedDSN(dsn string) string {
	_, query, _ := strings.Cut(dsn, "?")
	var modes, roots []string
	for _, pair := range strings.Split(query, "&") {
		key, value, _ := strings.Cut(pair, "=")
		switch key {
		case "sslmode":
			modes = append(modes, value)
		case "sslrootcert":
			roots = append(roots, value)
		}
	}
	if !slices.Equal(modes, []string{"verify-full"}) {
		return "sslmode " + strings.Join(modes, ",") + ", want verify-full alone"
	}
	if !slices.Equal(roots, []string{prodHostPostgresCAPath}) {
		return "sslrootcert " + strings.Join(roots, ",") + ", want " + prodHostPostgresCAPath
	}
	if !strings.Contains(dsn, "@"+prodHostPostgresHost+":") {
		return "not the host the server's certificate names, " + prodHostPostgresHost
	}
	return ""
}

// Each pod of our own charts that connects to platform-postgres from outside its namespace
// mounts the authority where its DSN looks for it, in every container: database-bootstrap
// runs its migrations in an init container.
func TestProdHostPostgresClientsMountTheServerAuthority(t *testing.T) {
	outputs := environmentOutputs(prodHost)
	for release, chart := range map[string]string{
		"loop-runtime-api":   "charts/loop-runtime-api",
		"loop-console":       "charts/loop-console",
		"database-bootstrap": "infra/helm/database-bootstrap",
	} {
		t.Run(release, func(t *testing.T) {
			out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", prodHost, release, chart, outputs...)
			pods := 0
			for _, kind := range []string{"Deployment", "Job"} {
				for _, workload := range renderedObjectsOfKind(t, out, kind) {
					pods++
					name, _ := dig(workload, "metadata", "name").(string)
					for _, problem := range unmountedAuthority(dig(workload, "spec", "template", "spec")) {
						t.Errorf("%s %s: %s", kind, name, problem)
					}
				}
			}
			if pods == 0 {
				t.Errorf("%s renders no workload in prod-host", release)
			}
		})
	}
}

// The version of the Kratos and Hydra charts whose render showed that the values below reach
// every pod that connects to the database.
const prodHostAuthChartVersion = "0.61.0"

// Kratos and Hydra are remote charts, so their values are judged, not their render. Both
// charts (prodHostAuthChartVersion) put deployment.extraVolumes and
// deployment.extraVolumeMounts in every pod that reaches the database: the server, its
// migration init container and Job, and Kratos's courier unless statefulSet.extraVolumes
// replaces them. A new version is refused until its render is checked again.
func TestProdHostAuthServersMountTheServerAuthority(t *testing.T) {
	outputs := environmentOutputs(prodHost)
	var listed []struct{ Name, Chart, Version string }
	if err := json.Unmarshal([]byte(helmfileRun(t, outputs, "-f", "infra/helmfile/core.helmfile.yaml.gotmpl", "-e", prodHost,
		"--selector", "name=ory-kratos", "--selector", "name=ory-hydra", "list", "--output=json")), &listed); err != nil {
		t.Fatalf("decode helmfile list: %v", err)
	}
	versions := map[string]string{}
	for _, release := range listed {
		versions[release.Name] = release.Version
	}
	for _, release := range []string{"ory-kratos", "ory-hydra"} {
		t.Run(release, func(t *testing.T) {
			if got := versions[release]; got != prodHostAuthChartVersion {
				t.Errorf("%s is chart version %q, and only %s was rendered to show that deployment.extraVolumes and extraVolumeMounts reach every pod that connects to platform-postgres. "+
					"Render the new version with the ory Helm repository (helmfile -e %s --selector name=%s template), check that every Deployment, StatefulSet and Job that connects to the database, and each of their containers, mounts %s at %s, then set prodHostAuthChartVersion to it",
					release, got, prodHostAuthChartVersion, prodHost, release, prodHostPostgresCAConfigMap, filepath.Dir(prodHostPostgresCAPath))
			}
			values := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, release, outputs...)
			key := strings.TrimPrefix(release, "ory-")
			deployment := dig(values, key, "deployment")
			if deployment == nil {
				deployment = dig(values, "deployment")
			}
			spec := map[string]any{
				"volumes":    dig(deployment, "extraVolumes"),
				"containers": []any{map[string]any{"name": "every container", "volumeMounts": dig(deployment, "extraVolumeMounts")}},
			}
			for _, problem := range unmountedAuthority(spec) {
				t.Errorf("deployment: %s", problem)
			}
			if replaced, _ := dig(values, "statefulSet", "extraVolumes").([]any); len(replaced) > 0 {
				t.Errorf("statefulSet.extraVolumes %v replaces the deployment's in Kratos's courier", replaced)
			}
		})
	}
}

// unmountedAuthority says which containers of a pod spec do not mount the ConfigMap with
// platform-postgres's authority where the DSNs look for it.
func unmountedAuthority(spec any) []string {
	volume := ""
	volumes, _ := dig(spec, "volumes").([]any)
	for _, v := range volumes {
		if dig(v, "configMap", "name") == prodHostPostgresCAConfigMap {
			volume, _ = dig(v, "name").(string)
		}
	}
	if volume == "" {
		return []string{"mounts no ConfigMap " + prodHostPostgresCAConfigMap}
	}
	var problems []string
	for _, field := range []string{"initContainers", "containers"} {
		containers, _ := dig(spec, field).([]any)
		for _, c := range containers {
			mounted := false
			mounts, _ := dig(c, "volumeMounts").([]any)
			for _, m := range mounts {
				if dig(m, "name") == volume && dig(m, "mountPath") == filepath.Dir(prodHostPostgresCAPath) {
					mounted = true
				}
			}
			if !mounted {
				problems = append(problems, fmt.Sprintf("container %v does not mount the authority at %s", dig(c, "name"), filepath.Dir(prodHostPostgresCAPath)))
			}
		}
	}
	return problems
}

// cert-manager issues platform-postgres's server certificate from an authority of its own,
// and trust-manager copies that authority's certificate, and nothing else, into the
// clients' namespaces. trust-manager reads Secrets only in cert-manager's namespace and
// writes only there: it never reads the database's.
func TestProdHostDistributesThePostgresServerAuthority(t *testing.T) {
	outputs := environmentOutputs(prodHost)
	postgres := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", prodHost, "platform-postgres", "infra/helm/platform-postgres", outputs...)
	cluster := renderedObject(t, postgres, "Cluster", "platform-postgres")
	for _, field := range []string{"serverTLSSecret", "serverCASecret"} {
		if got := dig(cluster, "spec", "certificates", field); got != "platform-postgres-server-tls" {
			t.Errorf("Cluster spec.certificates.%s = %v, want platform-postgres-server-tls", field, got)
		}
	}
	server := renderedObject(t, postgres, "Certificate", "platform-postgres-server")
	if server == nil {
		t.Fatal("platform-postgres renders no server Certificate")
	}
	if dig(server, "spec", "issuerRef", "kind") != "ClusterIssuer" || dig(server, "spec", "issuerRef", "name") != "platform-postgres-ca" {
		t.Errorf("the server Certificate is issued by %v, want the ClusterIssuer platform-postgres-ca", dig(server, "spec", "issuerRef"))
	}
	if names := anyStrings(dig(server, "spec", "dnsNames")); !slices.Contains(names, prodHostPostgresHost) {
		t.Errorf("the server Certificate names %v, not %s, the host every DSN connects to", names, prodHostPostgresHost)
	}

	trust := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", prodHost, "platform-postgres-trust", "infra/helm/platform-postgres-trust", outputs...)
	bundle := renderedObject(t, trust, "Bundle", prodHostPostgresCAConfigMap)
	if bundle == nil {
		t.Fatal("platform-postgres-trust renders no Bundle")
	}
	if got := dig(bundle, "spec", "target", "configMap", "key"); got != filepath.Base(prodHostPostgresCAPath) {
		t.Errorf("the Bundle writes key %v, want %s", got, filepath.Base(prodHostPostgresCAPath))
	}
	expressions, _ := dig(bundle, "spec", "target", "namespaceSelector", "matchExpressions").([]any)
	if len(expressions) != 1 || dig(expressions[0], "key") != "kubernetes.io/metadata.name" || dig(expressions[0], "operator") != "In" ||
		!slices.Equal(sorted(anyStrings(dig(expressions[0], "values"))), prodHostPostgresClientNamespaces) {
		t.Errorf("the Bundle targets %v, want the namespaces %v by name", expressions, prodHostPostgresClientNamespaces)
	}
	sources, _ := dig(bundle, "spec", "sources").([]any)
	if len(sources) != 1 || dig(sources[0], "secret", "name") == nil || dig(sources[0], "secret", "key") != "ca.crt" {
		t.Errorf("the Bundle copies %v, want the authority's ca.crt alone", sources)
	}

	manager := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, "trust-manager", outputs...)
	if got := dig(manager, "app", "trust", "namespace"); got != "cert-manager" {
		t.Errorf("trust-manager reads Secrets in %v, want cert-manager", got)
	}
	if got := sorted(anyStrings(dig(manager, "app", "targetNamespaces"))); !slices.Equal(got, prodHostPostgresClientNamespaces) {
		t.Errorf("trust-manager may write in %v, want only %v", got, prodHostPostgresClientNamespaces)
	}
	if got := dig(manager, "secretTargets", "enabled"); got == true {
		t.Error("trust-manager may write Secrets, and it only writes the authority's ConfigMap")
	}

	trace := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, "looptrace", outputs...)
	if got := dig(trace, "postgres", "external", "caSecret"); got != "platform-postgres-server-tls" {
		t.Errorf("looptrace verifies the server with %v, want platform-postgres-server-tls", got)
	}
}

// On prod-host the CNPG operator creates every database, from the Database objects of
// platform-postgres, and the owner loop_runtime has no CREATEDB: database-bootstrap must try
// to create none, not the chart's default list.
func TestProdHostBootstrapCreatesNoDatabase(t *testing.T) {
	out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", prodHost, "database-bootstrap", "infra/helm/database-bootstrap", environmentOutputs(prodHost)...)
	jobs := renderedObjectsOfKind(t, out, "Job")
	if len(jobs) == 0 {
		t.Fatal("database-bootstrap renders no Job in prod-host")
	}
	found := false
	for _, job := range jobs {
		containers, _ := dig(job, "spec", "template", "spec", "initContainers").([]any)
		for _, c := range containers {
			env, _ := dig(c, "env").([]any)
			for _, e := range env {
				if dig(e, "name") != "DATABASES" {
					continue
				}
				found = true
				if got := dig(e, "value"); got != "" {
					t.Errorf("container %v creates the databases %q, and the CNPG Cluster creates them all on prod-host", dig(c, "name"), got)
				}
			}
		}
	}
	if !found {
		t.Error("no init container of database-bootstrap reads DATABASES, so this test judged nothing")
	}

	// Every database a DSN of secrets.json names is created by the CNPG operator, from a
	// Database object of platform-postgres.
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "prod-host", "secrets.json"))
	if err != nil {
		t.Fatal(err)
	}
	postgres := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", prodHost, "platform-postgres", "infra/helm/platform-postgres", environmentOutputs(prodHost)...)
	created := map[string]bool{}
	for _, database := range renderedObjectsOfKind(t, postgres, "Database") {
		if dig(database, "spec", "ensure") == "present" && dig(database, "spec", "cluster", "name") == "platform-postgres" {
			name, _ := dig(database, "spec", "name").(string)
			created[name] = true
		}
	}
	dsns := postgresURL.FindAllString(string(raw), -1)
	if len(dsns) == 0 {
		t.Fatal("secrets.json holds no PostgreSQL DSN, so this test judged nothing")
	}
	for _, dsn := range dsns {
		path, _, _ := strings.Cut(dsn[strings.LastIndex(dsn, "@")+1:], "?")
		_, name, _ := strings.Cut(path, "/")
		if !created[name] {
			t.Errorf("a DSN of secrets.json connects to the database %q, and platform-postgres creates no Database object for it", name)
		}
	}
}

// With sniStrict, Traefik answers a handshake only with a certificate of its store that
// matches the SNI; the TLSStore's defaultCertificate is never one of them, so a route
// without spec.tls closed every connection with "unrecognized name" on host 2. origin-tls is
// therefore also a certificate of the default store, which serves app. and auth. on every
// route while sniStrict still refuses any other name.
func TestProdHostServesTheOriginCertificateUnderStrictSNI(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, "traefik", environmentOutputs(prodHost)...)
	if got := dig(values, "tlsOptions", "default", "sniStrict"); got != true {
		t.Errorf("tlsOptions.default.sniStrict = %v, want true", got)
	}
	served := false
	certificates, _ := dig(values, "tlsStore", "default", "certificates").([]any)
	for _, c := range certificates {
		if dig(c, "secretName") == "origin-tls" {
			served = true
		}
	}
	if !served {
		t.Errorf("tlsStore.default.certificates = %v: origin-tls is not in the store, and under sniStrict the defaultCertificate alone answers no SNI", certificates)
	}
}

// The console sells a plan only when its price is set (#1972): without one, checkout for
// that plan answers 503. prod-host has no secret store to carry the prices, and they are not
// secret, so its environment declares them and the console's ConfigMap carries all three.
func TestProdHostConsoleSellsEveryPlan(t *testing.T) {
	out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", prodHost, "loop-console", "charts/loop-console", environmentOutputs(prodHost)...)
	var data map[string]any
	for _, cm := range renderedObjectsOfKind(t, out, "ConfigMap") {
		if name, _ := dig(cm, "metadata", "name").(string); name == "loop-console" {
			data, _ = dig(cm, "data").(map[string]any)
		}
	}
	if data == nil {
		t.Fatal("loop-console renders no ConfigMap named loop-console in prod-host")
	}
	price := regexp.MustCompile(`^price_[A-Za-z0-9]+$`)
	for _, key := range []string{"STRIPE_PRICE_STARTER", "STRIPE_PRICE_PRO", "STRIPE_PRICE_TEAM"} {
		if got, _ := data[key].(string); !price.MatchString(got) {
			t.Errorf("ConfigMap loop-console %s = %q, want a Stripe price id", key, got)
		}
	}
}

// The console authorises every /v1/lens call (the edge's forward-auth) and mints the caller's
// LoopTrace key with LoopTrace's platform-admin credential, so it needs LoopTrace's address
// and that credential together: with the address alone it refuses to start, and without the
// address it never mounts the forward-auth route and the edge answers 404.
func TestProdHostConsoleReachesTheLens(t *testing.T) {
	out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", prodHost, "loop-console", "charts/loop-console", environmentOutputs(prodHost)...)
	wiring := lensWiring{}
	for _, cm := range renderedObjectsOfKind(t, out, "ConfigMap") {
		if name, _ := dig(cm, "metadata", "name").(string); name == "loop-console" {
			wiring.baseURL, _ = dig(cm, "data", "LENS_BASE_URL").(string)
		}
	}
	for _, d := range renderedObjectsOfKind(t, out, "Deployment") {
		if name, _ := dig(d, "metadata", "name").(string); name != "loop-console" {
			continue
		}
		containers, _ := dig(d, "spec", "template", "spec", "containers").([]any)
		for _, c := range containers {
			env, _ := dig(c, "env").([]any)
			for _, e := range env {
				if n, _ := dig(e, "name").(string); n == "LENS_PLATFORM_ADMIN_KEY" {
					wiring.keySecret, _ = dig(e, "valueFrom", "secretKeyRef", "name").(string)
					wiring.keyField, _ = dig(e, "valueFrom", "secretKeyRef", "key").(string)
				}
			}
		}
	}
	secrets := prodHostSecrets(t)
	wiring.keyValue = secrets["loop-runtime-system/"+wiring.keySecret][wiring.keyField]
	wiring.bootstrapValue = secrets["loop-runtime-data-plane/looptrace"][looptraceBootstrapField(t)]
	if !installsRelease(t, "core.helmfile.yaml.gotmpl", prodHost, "looptrace") {
		t.Fatal("prod-host installs no looptrace, so this test judged nothing")
	}
	for _, problem := range wiring.problems(true) {
		t.Error(problem)
	}
}

func TestLensWiringProblemsNamesEveryHalfMissing(t *testing.T) {
	const url = "http://looptrace.loop-runtime-data-plane.svc.cluster.local:4318"
	const token = "{generated:looptrace-admin-bootstrap-token}"
	whole := lensWiring{baseURL: url, keySecret: "k", keyField: "f", keyValue: token, bootstrapValue: token}
	for _, c := range []struct {
		name   string
		wiring lensWiring
		active bool
		want   int
	}{
		{"wired", whole, true, 0},
		{"lens off and nothing wired", lensWiring{}, false, 0},
		{"address without a key", lensWiring{baseURL: url}, true, 1},
		{"key without an address", lensWiring{keySecret: "k", keyField: "f", keyValue: token, bootstrapValue: token}, true, 1},
		{"key nobody writes", lensWiring{baseURL: url, keySecret: "k", keyField: "f", bootstrapValue: token}, true, 1},
		{"key LoopTrace does not accept", lensWiring{baseURL: url, keySecret: "k", keyField: "f", keyValue: "{generated:other}", bootstrapValue: token}, true, 1},
		{"another address", lensWiring{baseURL: "http://elsewhere:4318", keySecret: "k", keyField: "f", keyValue: token, bootstrapValue: token}, true, 1},
		{"lens off and an address left", lensWiring{baseURL: url}, false, 1},
	} {
		if got := c.wiring.problems(c.active); len(got) != c.want {
			t.Errorf("%s: problems = %q, want %d", c.name, got, c.want)
		}
	}
}

// lensWiring is what the console gets for the Lens: LoopTrace's address from its ConfigMap,
// and the Secret key its LENS_PLATFORM_ADMIN_KEY reads, with the value secrets.json writes
// there and the one it gives LoopTrace as its platform-admin bootstrap.
type lensWiring struct {
	baseURL, keySecret, keyField, keyValue, bootstrapValue string
}

const prodHostLooptraceURL = "http://looptrace.loop-runtime-data-plane.svc.cluster.local:4318"

func (w lensWiring) problems(lensActive bool) []string {
	if !lensActive {
		if w.baseURL != "" {
			return []string{"LoopTrace is not installed and the console still gets LENS_BASE_URL " + w.baseURL}
		}
		return nil
	}
	var problems []string
	switch {
	case w.baseURL == "":
		problems = append(problems, "the console gets no LENS_BASE_URL: it mounts no forward-auth route and /v1/lens answers 404")
	case w.baseURL != prodHostLooptraceURL:
		problems = append(problems, fmt.Sprintf("LENS_BASE_URL = %q, want LoopTrace's Service %q", w.baseURL, prodHostLooptraceURL))
	}
	switch {
	case w.keySecret == "" || w.keyField == "":
		problems = append(problems, "the console's LENS_PLATFORM_ADMIN_KEY reads no Secret key")
	case w.keyValue == "":
		problems = append(problems, fmt.Sprintf("secrets.json writes no %s in loop-runtime-system/%s, so the console starts with an address and no key", w.keyField, w.keySecret))
	case w.keyValue != w.bootstrapValue:
		problems = append(problems, fmt.Sprintf("the console's lens key is %s and LoopTrace's platform-admin bootstrap is %s", w.keyValue, w.bootstrapValue))
	}
	return problems
}

// prodHostSecrets reads secrets.json as namespace/name -> key -> the template of its value.
func prodHostSecrets(t *testing.T) map[string]map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "prod-host", "secrets.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Secrets []struct {
			Namespace string            `json:"namespace"`
			Name      string            `json:"name"`
			Data      map[string]string `json:"data"`
		} `json:"secrets"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]string{}
	for _, s := range doc.Secrets {
		out[s.Namespace+"/"+s.Name] = s.Data
	}
	return out
}

// looptraceBootstrapField is the key of LoopTrace's Secret its platform-admin bootstrap reads.
func looptraceBootstrapField(t *testing.T) string {
	t.Helper()
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, "looptrace", environmentOutputs(prodHost)...)
	secretEnv, _ := dig(values, "secretEnv").([]any)
	for _, e := range secretEnv {
		if name, _ := dig(e, "name").(string); name == "LOOPTRACE_PLATFORM_ADMIN_BOOTSTRAP" {
			key, _ := dig(e, "key").(string)
			return key
		}
	}
	t.Fatal("prod-host's looptrace reads no LOOPTRACE_PLATFORM_ADMIN_BOOTSTRAP")
	return ""
}

// A judge key is bound to the workspaces that may spend it, and a workspace is a tenant id the
// console generates (tn- and 16 hex digits, loop-console internal/auth/tenant.go): a name like
// the tenant's slug never matches a workspace (#1986).
func TestProdHostJudgeKeysAreBoundToTenantIDs(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, "looptrace", environmentOutputs(prodHost)...)
	env, _ := dig(values, "env").(map[string]any)
	checked := 0
	for name, v := range env {
		if !judgeKeyVariable.MatchString(name) || !strings.HasSuffix(name, "_WORKSPACES") {
			continue
		}
		list, _ := v.(string)
		for _, problem := range nonTenantWorkspaces(list) {
			t.Errorf("%s: %s", name, problem)
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("prod-host's looptrace binds no judge key to workspaces, so this test judged nothing")
	}
}

func TestNonTenantWorkspacesRefusesEveryOtherShape(t *testing.T) {
	for list, want := range map[string]int{
		"tn-40af4e652b4eddf9":                      0,
		"tn-40af4e652b4eddf9,tn-0123456789abcdef":  0,
		"tn-40af4e652b4eddf9, tn-0123456789abcdef": 0,
		"loopfactory":                              1,
		"tn-40AF4E652B4EDDF9":                      1,
		"tn-40af4e652b4eddf":                       1,
		"tn-40af4e652b4eddf9,default":              1,
		"":                                         1,
	} {
		if got := nonTenantWorkspaces(list); len(got) != want {
			t.Errorf("nonTenantWorkspaces(%q) = %q, want %d problems", list, got, want)
		}
	}
}

var tenantID = regexp.MustCompile(`^tn-[0-9a-f]{16}$`)

// nonTenantWorkspaces names each entry of a comma separated workspace list that is not a
// tenant id, and an empty list.
func nonTenantWorkspaces(list string) []string {
	if strings.TrimSpace(list) == "" {
		return []string{"the list is empty"}
	}
	var problems []string
	for _, w := range strings.Split(list, ",") {
		if w = strings.TrimSpace(w); !tenantID.MatchString(w) {
			problems = append(problems, fmt.Sprintf("%q is not a tenant id (tn- and 16 hex digits)", w))
		}
	}
	return problems
}
