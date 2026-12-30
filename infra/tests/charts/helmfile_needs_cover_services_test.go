// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A release that calls another release's Service must list that release in its `needs`.
// helmfile installs releases with no path between them at the same time, so a client can
// start before the DNS name of the Service it calls exists, and a client that exits on its
// first failed lookup crash-loops until it does. opencost did this on preprod's first
// install: it queries metrics-store and needed only prometheus (#932).
//
// For every release of every helmfile, in every environment, the test reads the addresses
// in what the release installs: the values helmfile hands it and, for a chart that renders
// without a registry, its manifests. Every address of an in-cluster Service (name.namespace,
// name.namespace.svc, name.namespace.svc.cluster.local, or a backendRef of kind Service) is
// matched to the release that owns the Service: the release that renders it, or the release
// whose name the Service starts with, as the third-party charts name theirs. That release
// must be reachable through the client's needs, unless notNeeded says why the client does
// not wait for it.

// serviceAddress matches name.namespace[.svc[.cluster.local]] after a scheme, an @ or a
// start of value, and before a port, a path or the end of the host.
var serviceAddress = regexp.MustCompile(`(?:^|[/@"'\s=,])([a-z0-9]([-a-z0-9]*[a-z0-9])?)\.([a-z0-9]([-a-z0-9]*[a-z0-9])?)(\.svc(\.cluster\.local)?)?(?:$|[:/"'\s,?])`)

// unownedServices are the Services that exist in the cluster although no release of its
// helmfile installs them, keyed namespace/name or env:namespace/name, with what puts each
// there. Every other address must have an owner in the same cluster: a Service another
// cluster runs is not reachable by its in-cluster name (#938). An endpoint outside the
// clusters is named by a host that is not name.namespace[.svc], and needs no entry.
var unownedServices = map[string]string{
	"default/kubernetes":   "the API server's own Service, there before any release",
	"kube-system/kube-dns": "the cluster DNS, an EKS add-on or part of k3s",
	"secrets-system/openbao": "on core, a selector-less Service in front of the secrets cluster's OpenBao, which " +
		"infra/preprod/openbao-ready.sh and infra/staging/openbao.sh write before the core sync",
	"standalone:loop-runtime-system/loop-runtime-api":       "tilt up runs loop-runtime-api in standalone, not the helmfile",
	"standalone-multi:loop-runtime-system/loop-runtime-api": "tilt up runs loop-runtime-api in standalone-multi, not the helmfile",
}

// Why a client may start before a Service it names exists.
const (
	scrapedTarget   = "Prometheus scrapes and probes its targets on an interval: an absent target is a failed scrape, not a failed start"
	remoteWrite     = "Prometheus keeps the samples in its WAL and retries the remote write; metrics-store needs prometheus, so the reverse need would be a cycle"
	grafanaSource   = "Grafana queries a datasource only when a panel or Explore asks for it"
	argoCDAtRuntime = "Argo CD reads repositories when it reconciles and calls webhooks on events, retrying both"
	otlpExporter    = "the OpenTelemetry exporter sends batches in the background and drops them while the collector is absent; startup does not wait for it"
	perRequest      = "resolved for each request it proxies or authorizes: an absent Service fails that request, not the start"
	lazyJWKS        = "the issuer is compared, and the JWKS is fetched on the first token check and cached (contracts/jwt Validator), not at startup"
	waitsForDB      = "its wait-for-postgres init container holds the pod until the service's database opens (#418)"
	tenantCluster   = "loopdatabases opens a tenant cluster when it creates or serves a database there; 0 restarts on preprod's first install"
	perConnection   = "resolved for each client connection the proxy accepts"
	pollerTick      = "the data-plane poller queries the store on each tick"
	veleroLocation  = "Velero validates its backup storage location on an interval and marks it Unavailable until it answers"
	signedName      = "the names a role of the pki-delivery CA may sign for the cell gateway's certificate (#1094); nothing dials them"
)

// notNeeded are client -> Service pairs that are exempt from the rule, with the reason.
var notNeeded = map[string]string{
	"monitoring/prometheus -> velero-system/velero":                                                               scrapedTarget,
	"monitoring/prometheus -> monitoring/blackbox-exporter-prometheus-blackbox-exporter":                          scrapedTarget,
	"monitoring/prometheus -> loop-runtime-system/loop-runtime-api":                                               scrapedTarget,
	"monitoring/prometheus -> loop-runtime-data-plane/loopmem":                                                    scrapedTarget,
	"monitoring/prometheus -> monitoring/metrics-store":                                                           remoteWrite,
	"monitoring/grafana -> monitoring/metrics-store":                                                              grafanaSource,
	"monitoring/grafana -> monitoring/tempo":                                                                      grafanaSource,
	"argocd/argocd -> loop-runtime-system/gitea-http":                                                             argoCDAtRuntime,
	"argocd/argocd -> loop-runtime-system/loop-runtime-api":                                                       argoCDAtRuntime,
	"loop-runtime-system/loop-runtime-api -> monitoring/otel-collector-opentelemetry-collector":                   otlpExporter,
	"loop-runtime-system/loop-console -> monitoring/otel-collector-opentelemetry-collector":                       otlpExporter,
	"loop-runtime-system/loop-runtime-api -> monitoring/metrics-store":                                            pollerTick,
	"loop-runtime-system/loop-runtime-api -> loop-runtime-auth/ory-hydra-public":                                  lazyJWKS,
	"loop-runtime-system/loop-runtime-mcp -> loop-runtime-auth/ory-hydra-public":                                  lazyJWKS,
	"loop-runtime-system/loop-console -> loop-runtime-data-plane/loopstore":                                       perRequest,
	"loop-runtime-system/loop-console -> loop-runtime-data-plane/looptrace":                                       perRequest,
	"loop-runtime-system/loop-edge -> loop-runtime-system/loop-runtime-api":                                       perRequest,
	"loop-runtime-system/public-routes -> loop-runtime-system/loop-console":                                       perRequest,
	"loop-runtime-mcp/mcp-gateway -> loop-runtime-system/loop-runtime-mcp":                                        perRequest,
	"loop-runtime-data-plane/loopdatabases -> loop-runtime-data-plane/platform-postgres-rw":                       waitsForDB,
	"loop-runtime-data-plane/loopguardrails -> loop-runtime-data-plane/platform-postgres-rw":                      waitsForDB,
	"loop-runtime-data-plane/loopmem -> loop-runtime-data-plane/platform-postgres-rw":                             waitsForDB,
	"loop-runtime-data-plane/loopprompt -> loop-runtime-data-plane/platform-postgres-rw":                          waitsForDB,
	"loop-runtime-data-plane/looprag -> loop-runtime-data-plane/platform-postgres-rw":                             waitsForDB,
	"loop-runtime-data-plane/loopskills -> loop-runtime-data-plane/platform-postgres-rw":                          waitsForDB,
	"loop-runtime-data-plane/loopskills -> loop-runtime-data-plane/loopskills-postgres-rw":                        waitsForDB,
	"loop-runtime-data-plane/loopstore -> loop-runtime-data-plane/platform-postgres-rw":                           waitsForDB,
	"loop-runtime-data-plane/looptrace -> loop-runtime-data-plane/platform-postgres-rw":                           waitsForDB,
	"loop-runtime-data-plane/loopdatabases -> loop-runtime-tenant-databases/tenant-postgres-1-rw":                 tenantCluster,
	"loop-runtime-tenant-databases/loopdatabases-proxy -> loop-runtime-data-plane/loopdatabases":                  perConnection,
	"loop-runtime-tenant-databases/loopdatabases-proxy -> loop-runtime-tenant-databases/tenant-postgres-1-pooler": perConnection,
	"velero-system/velero -> loop-runtime-system/minio":                                                           veleroLocation,
	"secrets-system/openbao-init -> loop-runtime-system/loop-runtime-cell-gateway":                                signedName,
}

// notCalling are the kinds whose text names a Service without calling it: a CRD's schema and
// documentation, and an admission policy, whose CEL expressions the API server evaluates in
// its own process (a rule that compares a Service's external name to an address calls nothing).
var notCalling = map[string]bool{
	"CustomResourceDefinition":  true,
	"ValidatingAdmissionPolicy": true,
	"MutatingAdmissionPolicy":   true,
}

// skippedKeys hold text that names a Service without calling it: a CRD's documentation and
// a certificate's names.
var skippedKeys = map[string]bool{"description": true, "dnsNames": true}

// managedDatabaseEnv is the connection of managed databases, in the shapes the helmfiles
// read from the environment.
var managedDatabaseEnv = []string{
	"HYDRA_DSN=postgres://hydra@drill-pg.example:25060/hydra?sslmode=require",
	"KRATOS_DSN=postgres://kratos@drill-pg.example:25060/kratos?sslmode=require",
	"GITEA_HOST=drill-pg.example", "GITEA_PORT=25060", "GITEA_DB=gitea", "GITEA_USER=gitea", "GITEA_PASSWORD=unused",
	"GITEA_REDIS_HOST=drill-redis.example", "GITEA_REDIS_PORT=25061", "GITEA_REDIS_PASSWORD=unused",
}

// releaseScan is what one release's values and manifests say about Services.
type releaseScan struct {
	namespace  string            // the release's namespace, for a reference that names none
	namespaces map[string]bool   // the namespaces of the helmfile's releases
	calls      map[string]string // namespace/name -> where the release names it
	creates    []string          // namespace/name of the Services the release creates
}

// call records that the release names service. A bare name.namespace counts only where
// namespace is one the helmfile installs into: github.com has the same shape. An address
// that says it is a Service (a .svc suffix, a backendRef of kind Service) always counts,
// so one into a namespace no release of the cluster fills is reported, not dropped.
func (s *releaseScan) call(service, where string, isService bool) {
	namespace, _, _ := strings.Cut(service, "/")
	if !isService && !s.namespaces[namespace] {
		return
	}
	if _, seen := s.calls[service]; !seen {
		s.calls[service] = where
	}
}

// walk reads a decoded YAML tree: every address of an in-cluster Service in its strings,
// every reference to a Service by kind, name and namespace (a Gateway API backendRef), and
// every manifest embedded as text in a value (extraManifests).
func (s *releaseScan) walk(node any, path string) {
	switch v := node.(type) {
	case map[string]any:
		if kind, _ := v["kind"].(string); notCalling[kind] {
			return
		}
		if v["kind"] == "Service" {
			if metadata, ok := v["metadata"].(map[string]any); ok {
				namespace, _ := metadata["namespace"].(string)
				if namespace == "" {
					namespace = s.namespace
				}
				s.creates = append(s.creates, namespace+"/"+fmt.Sprint(metadata["name"]))
				return
			}
			if name, ok := v["name"].(string); ok {
				namespace, _ := v["namespace"].(string)
				if namespace == "" {
					namespace = s.namespace
				}
				s.call(namespace+"/"+name, path, true)
			}
		}
		for key, child := range v {
			if !skippedKeys[key] {
				s.walk(child, path+"."+key)
			}
		}
	case []any:
		for i, child := range v {
			s.walk(child, fmt.Sprintf("%s[%d]", path, i))
		}
	case string:
		if strings.Contains(v, "\n") && strings.Contains(v, "kind:") {
			if docs, err := decodeDocuments(v); err == nil {
				for _, doc := range docs {
					s.walk(doc, path)
				}
			}
		}
		for _, m := range serviceAddress.FindAllStringSubmatch(v, -1) {
			s.call(m[3]+"/"+m[1], path, m[5] != "")
		}
	}
}

func decodeDocuments(text string) ([]any, error) {
	var docs []any
	dec := yaml.NewDecoder(strings.NewReader(text))
	for {
		var doc any
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}
		if err != nil {
			return nil, err
		}
		docs = append(docs, doc)
	}
}

// walkFiles scans every YAML file under dir. A missing dir is a release that was not rendered.
func (s *releaseScan) walkFiles(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return
	}
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		docs, err := decodeDocuments(string(raw))
		if err != nil {
			return fmt.Errorf("decode %s: %w", path, err)
		}
		for _, doc := range docs {
			s.walk(doc, filepath.Base(path))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestEveryReleaseNeedsTheServicesItCalls(t *testing.T) {
	environments := map[string][]string{
		"core.helmfile.yaml.gotmpl":    helmfileEnvironments(t),
		"build.helmfile.yaml.gotmpl":   deliveryEnvironments(t),
		"cell.helmfile.yaml.gotmpl":    deliveryEnvironments(t),
		"secrets.helmfile.yaml.gotmpl": {"preprod", "prod", "staging", "vault-local"},
	}
	for helmfile, envs := range environments {
		for _, env := range envs {
			t.Run(strings.TrimSuffix(helmfile, ".helmfile.yaml.gotmpl")+"/"+env, func(t *testing.T) {
				t.Parallel()
				checkNeedsCoverServices(t, helmfile, env)
			})
		}
	}
}

func checkNeedsCoverServices(t *testing.T, helmfile, env string) {
	outputs := append(append(append([]string{}, helmfileBuildEnv...), uniqueEnvOutputs(env)...), managedDatabaseEnv...)
	releases := builtReleases(t, outputs, helmfile, env)
	installed := map[string]builtRelease{}
	namespaces := map[string]bool{"default": true, "kube-system": true}
	for _, r := range releases {
		if r.Installed != nil && !*r.Installed {
			continue
		}
		installed[r.Namespace+"/"+r.Name] = r
		namespaces[r.Namespace] = true
	}
	if len(installed) == 0 {
		t.Fatal("no installed release: this test checked nothing")
	}

	// Every installed release by name, less those that refuse to render (#605).
	var selectors []string
	for _, r := range installed {
		if !slices.Contains(notRendered[env], r.Name) {
			selectors = append(selectors, "--selector", "name="+r.Name)
		} else {
			delete(installed, r.Namespace+"/"+r.Name)
		}
	}
	valuesDir := t.TempDir()
	helmfileRun(t, outputs, append(append([]string{"-f", "infra/helmfile/" + helmfile, "-e", env}, selectors...),
		"--output-file-template", filepath.Join(valuesDir, "{{ .Release.Namespace }}.{{ .Release.Name }}.yaml"), "write-values")...)

	rendered := localReleases(t, helmfile, env)
	renderDir := t.TempDir()
	if len(rendered) > 0 {
		args := []string{"-f", "infra/helmfile/" + helmfile, "-e", env}
		for _, name := range rendered {
			args = append(args, "--selector", "name="+name)
		}
		args = append(args, "--output-dir", renderDir, "--output-dir-template", "{{ .OutputDir }}/{{ .Release.Namespace }}.{{ .Release.Name }}")
		helmfileRun(t, outputs, append(args, "template")...)
	}

	scans := map[string]*releaseScan{}
	owner := map[string]string{}
	for key, r := range installed {
		scan := &releaseScan{namespace: r.Namespace, namespaces: namespaces, calls: map[string]string{}}
		raw, err := os.ReadFile(filepath.Join(valuesDir, r.Namespace+"."+r.Name+".yaml"))
		if err != nil {
			t.Fatalf("%s: helmfile wrote no values: %v", key, err)
		}
		docs, err := decodeDocuments(string(raw))
		if err != nil {
			t.Fatalf("%s: decode its values: %v", key, err)
		}
		for _, doc := range docs {
			scan.walk(doc, "values")
		}
		scan.walkFiles(t, filepath.Join(renderDir, r.Namespace+"."+r.Name))
		for _, svc := range scan.creates {
			owner[svc] = key
		}
		scans[key] = scan
	}
	ownerOf := func(service string) (string, bool) {
		if o, ok := owner[service]; ok {
			return o, true
		}
		namespace, name, _ := strings.Cut(service, "/")
		best := ""
		for key, r := range installed {
			if r.Namespace == namespace && (name == r.Name || strings.HasPrefix(name, r.Name+"-")) && len(r.Name) > len(installed[best].Name) {
				best = key
			}
		}
		return best, best != ""
	}

	// The releases reachable from each release through needs.
	var reach func(key string, seen map[string]bool)
	reach = func(key string, seen map[string]bool) {
		for _, entry := range installed[key].Needs {
			parts := strings.Split(entry, "/")
			namespace := installed[key].Namespace
			if len(parts) >= 2 {
				namespace = parts[len(parts)-2]
			}
			next := namespace + "/" + parts[len(parts)-1]
			if !seen[next] {
				seen[next] = true
				reach(next, seen)
			}
		}
	}

	keys := make([]string, 0, len(installed))
	for key := range installed {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		scan := scans[key]
		reachable := map[string]bool{}
		reach(key, reachable)
		services := make([]string, 0, len(scan.calls))
		for svc := range scan.calls {
			services = append(services, svc)
		}
		sort.Strings(services)
		for _, svc := range services {
			if _, ok := notNeeded[key+" -> "+svc]; ok {
				continue
			}
			o, ok := ownerOf(svc)
			_, unowned := unownedServices[svc]
			if _, inEnv := unownedServices[env+":"+svc]; inEnv {
				unowned = true
			}
			switch {
			case !ok && unowned:
			case !ok:
				t.Errorf("%s calls %s (%s), which no release of %s installs", key, svc, scan.calls[svc], helmfile)
			case o == key:
			case !reachable[o]:
				t.Errorf("%s calls %s (%s), owned by %s, which is not in its needs", key, svc, scan.calls[svc], o)
			}
		}
	}
}

// The scan must see every form a release names a Service in, or the test above passes on
// releases it could not read.
func TestServiceScanReadsEveryAddressForm(t *testing.T) {
	scan := &releaseScan{
		namespace:  "loop-runtime-mcp",
		namespaces: map[string]bool{"monitoring": true, "loop-runtime-auth": true, "loop-runtime-mcp": true},
		calls:      map[string]string{},
	}
	docs, err := decodeDocuments(`
url: http://metrics-store.monitoring.svc.cluster.local:9090
dsn: postgres://u@platform.monitoring.svc:5432/db
short: "loki.monitoring:3100"
external: https://github.com/example
otherCluster: http://loki.build-only.svc.cluster.local:3100
bareUnknown: http://grafana.example:3000
jwks:
  remote:
    backendRef: {kind: Service, name: ory-hydra-public, namespace: loop-runtime-auth, port: 4444}
sameNamespace:
  backendRef: {kind: Service, name: mcp-local, port: 8080}
extraManifests:
  - |
    apiVersion: v1
    kind: Service
    metadata: {name: metrics-proxy, namespace: monitoring}
crd:
  kind: CustomResourceDefinition
  spec: {default: http://ignored.monitoring:80}
policy:
  apiVersion: admissionregistration.k8s.io/v1
  kind: ValidatingAdmissionPolicy
  spec:
    validations:
      - expression: "object.spec.externalName == 'compared.monitoring.svc.cluster.local'"
certificate:
  dnsNames: [openbao.monitoring.svc]
  description: see tempo.monitoring
`)
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range docs {
		scan.walk(doc, "values")
	}
	var calls []string
	for svc := range scan.calls {
		calls = append(calls, svc)
	}
	sort.Strings(calls)
	want := []string{"build-only/loki", "loop-runtime-auth/ory-hydra-public", "loop-runtime-mcp/mcp-local", "monitoring/loki", "monitoring/metrics-store", "monitoring/platform"}
	if !slices.Equal(calls, want) {
		t.Errorf("calls = %q, want %q", calls, want)
	}
	if !slices.Equal(scan.creates, []string{"monitoring/metrics-proxy"}) {
		t.Errorf("creates = %q, want the Service of the embedded manifest", scan.creates)
	}
}
