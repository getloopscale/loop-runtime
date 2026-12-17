// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// loopdatabases gives each workspace a PostgreSQL database of its own
// (getloopscale/loop-runtime#271). Its directory lives on platform-postgres like every data-plane
// service; the customer databases are created at run time on tenant-postgres-1, from a template
// database, by a provisioner role that holds CREATEDB and CREATEROLE and nothing more.
func renderStagingLoopdatabases(t *testing.T) string {
	t.Helper()
	return helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loopdatabases",
		"infra/helm/data-plane-service", stagingOutputs...)
}

func renderStagingTenantPostgres(t *testing.T) string {
	t.Helper()
	return helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "tenant-postgres-1",
		"infra/helm/platform-postgres", helmfileCoreEnv...)
}

func TestStaging_RunsLoopdatabasesWithItsDirectoryOnThePlatformPostgres(t *testing.T) {
	if !releaseInEnvironment(t, "staging", "loopdatabases").Installed {
		t.Fatal("staging does not install the loopdatabases release")
	}
	database := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "platform-postgres",
		"infra/helm/platform-postgres", stagingOutputs...)
	db := renderedObject(t, database, "Database", "platform-postgres-loopdatabases")
	if db == nil {
		t.Fatal("platform-postgres renders no Database for loopdatabases")
	}
	if got := dig(db, "spec", "owner"); got != "loopdatabases" {
		t.Errorf("the loopdatabases directory is owned by %v, want loopdatabases", got)
	}
	if renderedObject(t, renderStagingLoopdatabases(t), "ExternalSecret", "loopdatabases-postgres-role") == nil {
		t.Error("the loopdatabases release does not write the Secret its directory role reads")
	}
}

func TestStaging_LoopdatabasesRunsThePublishedImage(t *testing.T) {
	deployment := renderedObject(t, renderStagingLoopdatabases(t), "Deployment", "loopdatabases")
	if deployment == nil {
		t.Fatal("the loopdatabases release renders no Deployment")
	}
	container := dig(deployment, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
	image, _ := dig(container, "image").(string)
	if !regexp.MustCompile(`^ghcr\.io/getloopscale/loopdatabases:develop-[0-9a-f]{7}$`).MatchString(image) {
		t.Errorf("loopdatabases runs %q, want ghcr.io/getloopscale/loopdatabases at a develop build", image)
	}
	if got := dig(deployment, "spec", "template", "spec", "securityContext", "runAsUser"); got != 1000 {
		t.Errorf("loopdatabases runs as uid %v, want the image's node user 1000", got)
	}
	names := containerEnvNames(t, deployment)
	for _, name := range []string{
		"LOOPDATABASES_PG_URI", "LOOPDATABASES_PLATFORM_ADMIN_KEY", "LOOPDATABASES_CLUSTERS",
		"LOOPDATABASES_CLUSTER_URI_TENANT_POSTGRES_1",
	} {
		if !names[name] {
			t.Errorf("loopdatabases is not given %s", name)
		}
	}
}

// CREATE DATABASE and DROP DATABASE ... WITH (FORCE) do not run through a transaction pooler,
// so the provisioner reaches the tenant primary itself, and checks its certificate.
func TestStaging_LoopdatabasesReachesTheTenantPrimaryWithAVerifiedCertificate(t *testing.T) {
	deployment := renderedObject(t, renderStagingLoopdatabases(t), "Deployment", "loopdatabases")
	if deployment == nil {
		t.Fatal("the loopdatabases release renders no Deployment")
	}
	container := dig(deployment, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
	var uri string
	for _, e := range dig(container, "env").([]any) {
		m := e.(map[string]any)
		if m["name"] == "LOOPDATABASES_CLUSTER_URI_TENANT_POSTGRES_1" {
			uri, _ = m["value"].(string)
		}
	}
	for _, want := range []string{"@tenant-postgres-1-rw.", "sslmode=verify-full", "sslrootcert=/etc/tenant-postgres-1-ca/ca.crt"} {
		if !strings.Contains(uri, want) {
			t.Errorf("the tenant cluster URI does not hold %q", want)
		}
	}
	mounted := false
	for _, m := range asSlice(dig(container, "volumeMounts")) {
		if dig(m, "mountPath") == "/etc/tenant-postgres-1-ca" {
			mounted = true
		}
	}
	if !mounted {
		t.Error("the tenant cluster's CA is not mounted where the URI reads it")
	}
}

// #418: the service opens a database on every cluster of LOOPDATABASES_CLUSTERS at boot and exits
// when one does not exist yet, so its pod waits for each of them first.
func TestLoopdatabasesWaitsForTheDatabaseOfEveryCluster(t *testing.T) {
	for env, outputs := range map[string][]string{"staging": stagingOutputs, "preprod": preprodOutputs} {
		t.Run(env, func(t *testing.T) {
			doc := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", env, "loopdatabases", "infra/helm/data-plane-service", outputs...)
			deployment := renderedObject(t, doc, "Deployment", "loopdatabases")
			if deployment == nil {
				t.Fatal("the loopdatabases release renders no Deployment")
			}
			var clusters []struct{ Name string }
			for _, e := range asSlice(dig(asSlice(dig(deployment, "spec", "template", "spec", "containers"))[0], "env")) {
				if dig(e, "name") == "LOOPDATABASES_CLUSTERS" {
					value, _ := dig(e, "value").(string)
					if err := json.Unmarshal([]byte(value), &clusters); err != nil {
						t.Fatal(err)
					}
				}
			}
			if len(clusters) == 0 {
				t.Fatal("LOOPDATABASES_CLUSTERS names no cluster")
			}
			var script string
			for _, c := range asSlice(dig(deployment, "spec", "template", "spec", "initContainers")) {
				if dig(c, "name") == "wait-for-other-databases" {
					script = fmt.Sprint(dig(c, "command"))
				}
			}
			for _, cluster := range clusters {
				uri := "LOOPDATABASES_CLUSTER_URI_" + strings.ToUpper(strings.ReplaceAll(cluster.Name, "-", "_"))
				if !strings.Contains(script, `"$`+uri+`"`) {
					t.Errorf("no init container waits for the database of %s (%s)", cluster.Name, uri)
				}
			}

		})
	}
}

// The tenant cluster declares two databases: the template every customer database is copied
// from, and the one the provisioner connects to. Both are owned by the provisioner. Customer
// databases stay out of the environment: the service creates them, and a release that
// declared them would be a second writer.
func TestStaging_TenantPostgresDeclaresTheTemplateAndTheProvisionersDatabase(t *testing.T) {
	dbs := map[string]map[string]any{}
	for _, db := range renderedObjectsOfKind(t, renderStagingTenantPostgres(t), "Database") {
		name, _ := dig(db, "spec", "name").(string)
		dbs[name] = db
	}
	if len(dbs) != 2 || dbs["tenant_template"] == nil || dbs["loopdatabases_admin"] == nil {
		t.Fatalf("the release declares %v, want tenant_template and loopdatabases_admin", keysOf(dbs))
	}
	if got := dig(dbs["tenant_template"], "spec", "isTemplate"); got != true {
		t.Errorf("tenant_template isTemplate = %v, want true", got)
	}
	for name, db := range dbs {
		if got := dig(db, "spec", "owner"); got != "loopdatabases_provisioner" {
			t.Errorf("%s is owned by %v, want loopdatabases_provisioner", name, got)
		}
	}
}

// #328: a grant in postInitSQL runs once, when the cluster is created, so a cluster that
// existed before it never got it and loopdatabases crash-looped on "permission denied for
// database postgres". The provisioner connects to a database it owns, which the operator
// reconciles on every cluster, new or not, and whose CONNECT is taken from PUBLIC by the
// same object.
func TestStaging_TheProvisionerConnectsToADatabaseTheOperatorReconciles(t *testing.T) {
	deployment := renderedObject(t, renderStagingLoopdatabases(t), "Deployment", "loopdatabases")
	container := dig(deployment, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
	var uri string
	for _, e := range dig(container, "env").([]any) {
		if m := e.(map[string]any); m["name"] == "LOOPDATABASES_CLUSTER_URI_TENANT_POSTGRES_1" {
			uri, _ = m["value"].(string)
		}
	}
	if !strings.Contains(uri, ":5432/loopdatabases_admin?") {
		t.Errorf("the provisioner's URI %q does not name loopdatabases_admin", uri)
	}

	rendered := renderStagingTenantPostgres(t)
	var admin map[string]any
	for _, db := range renderedObjectsOfKind(t, rendered, "Database") {
		if dig(db, "spec", "name") == "loopdatabases_admin" {
			admin = db
		}
	}
	revoked := false
	for _, p := range asSlice(dig(admin, "spec", "permissions", "connect")) {
		if dig(p, "name") == "public" && dig(p, "type") == "revoke" {
			revoked = true
		}
	}
	if !revoked {
		t.Error("loopdatabases_admin does not take CONNECT from PUBLIC")
	}

	cluster := renderedObjectsOfKind(t, rendered, "Cluster")[0]
	for _, s := range asSlice(dig(cluster, "spec", "bootstrap", "initdb", "postInitSQL")) {
		if strings.Contains(s.(string), "GRANT") || strings.Contains(s.(string), "CREATE ROLE") {
			t.Errorf("postInitSQL holds %q, which an existing cluster never receives", s)
		}
	}
	roles := 0
	for _, r := range asSlice(dig(cluster, "spec", "managed", "roles")) {
		if dig(r, "name") == "loopdatabases_provisioner" {
			roles++
		}
	}
	if roles != 1 {
		t.Errorf("the cluster manages loopdatabases_provisioner %d times, want once", roles)
	}
}

// A PostgreSQL name may hold an underscore; a Kubernetes object name may not. The API server
// refused tenant-postgres-1-tenant_template and the staging deploy of 7073b8b failed on it.
func TestStaging_PostgresDatabaseObjectsHaveValidKubernetesNames(t *testing.T) {
	rfc1123 := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	platform := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "platform-postgres",
		"infra/helm/platform-postgres", stagingOutputs...)
	for _, rendered := range []string{renderStagingTenantPostgres(t), platform} {
		for _, db := range renderedObjectsOfKind(t, rendered, "Database") {
			name, _ := dig(db, "metadata", "name").(string)
			if !rfc1123.MatchString(name) || len(name) > 253 {
				t.Errorf("Database object %q is not a valid Kubernetes name (database %v)", name, dig(db, "spec", "name"))
			}
		}
	}
}

// The provisioner may create databases and roles and nothing else: no superuser, no
// replication, no row-level security bypass.
func TestStaging_TheProvisionerHoldsCreatedbAndCreateroleOnly(t *testing.T) {
	cluster := renderedObjectsOfKind(t, renderStagingTenantPostgres(t), "Cluster")[0]
	var role map[string]any
	for _, r := range asSlice(dig(cluster, "spec", "managed", "roles")) {
		if dig(r, "name") == "loopdatabases_provisioner" {
			role, _ = r.(map[string]any)
		}
	}
	if role == nil {
		t.Fatal("the tenant cluster manages no loopdatabases_provisioner role")
	}
	for field, want := range map[string]any{
		"createdb": true, "createrole": true, "superuser": false, "replication": false, "bypassrls": false,
	} {
		if got, ok := role[field]; ok && got != want || !ok && want == true {
			t.Errorf("loopdatabases_provisioner %s = %v, want %v", field, got, want)
		}
	}
	if renderedObject(t, renderStagingTenantPostgres(t), "ExternalSecret", "loopdatabases-provisioner-role") == nil {
		t.Error("the tenant release does not write the provisioner's password Secret")
	}
}

// A new database lets PUBLIC connect by default. The bootstrap takes that away on the
// databases every customer role could otherwise reach.
func TestStaging_TenantPostgresRevokesPublicConnect(t *testing.T) {
	cluster := renderedObjectsOfKind(t, renderStagingTenantPostgres(t), "Cluster")[0]
	var statements []string
	for _, s := range asSlice(dig(cluster, "spec", "bootstrap", "initdb", "postInitSQL")) {
		statements = append(statements, s.(string))
	}
	joined := strings.Join(statements, "\n")
	for _, db := range []string{"postgres", "template1"} {
		if !strings.Contains(joined, "REVOKE CONNECT ON DATABASE "+db+" FROM PUBLIC") {
			t.Errorf("postInitSQL does not revoke CONNECT on %s from PUBLIC", db)
		}
	}
}

// Customers reach their databases through the pooler; the only pod that reaches the tenant
// primary directly is loopdatabases, for the statements a pooler cannot carry.
func TestStaging_TenantPostgresAdmitsOnlyLoopdatabasesDirectly(t *testing.T) {
	policy := renderedObject(t, renderStagingTenantPostgres(t), "NetworkPolicy", "tenant-postgres-1")
	if !policyAdmits(policy, "app.kubernetes.io/name", "loopdatabases", 5432) {
		t.Error("the tenant cluster does not admit loopdatabases on 5432")
	}
	for _, rule := range asSlice(dig(policy, "spec", "ingress")) {
		for _, peer := range asSlice(dig(rule, "from")) {
			name := dig(peer, "podSelector", "matchLabels", "app.kubernetes.io/name")
			if name != nil && name != "loopdatabases" {
				t.Errorf("the tenant cluster admits %v directly", name)
			}
		}
	}
}

func TestStaging_LoopConsoleReadsTheLoopdatabasesKeySecret(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loop-console",
		"charts/loop-console", stagingOutputs...)
	deployment := renderedObject(t, rendered, "Deployment", "loop-console")
	if deployment == nil {
		t.Fatal("the loop-console release renders no Deployment")
	}
	container := dig(deployment, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
	sources, _ := dig(container, "envFrom").([]any)
	for _, s := range sources {
		if dig(s.(map[string]any), "secretRef", "name") == "loopdatabases-platform-admin" {
			return
		}
	}
	t.Errorf("loop-console envFrom = %v, want the Secret loopdatabases-platform-admin", sources)
}

// The operator keeps the tenant CA in tenant-postgres-1-ca together with its private key. The
// certificate reaches loopdatabases' namespace through a store whose account may get that one
// Secret, and the copy asks for ca.crt alone: the key never leaves the tenant namespace.
func TestStaging_OnlyTheTenantCACertificateLeavesItsNamespace(t *testing.T) {
	tenant := renderStagingTenantPostgres(t)
	role := renderedObject(t, tenant, "Role", "tenant-postgres-1-ca-reader")
	if role == nil {
		t.Fatal("the tenant release renders no Role for the CA reader")
	}
	rules := asSlice(dig(role, "rules"))
	if len(rules) != 1 {
		t.Fatalf("the CA reader's Role has %d rules, want 1", len(rules))
	}
	if got := fmt.Sprint(dig(rules[0], "resources")); got != "[secrets]" {
		t.Errorf("the CA reader may read %s, want [secrets]", got)
	}
	if got := fmt.Sprint(dig(rules[0], "verbs")); got != "[get]" {
		t.Errorf("the CA reader may %s, want [get] only", got)
	}
	if got := fmt.Sprint(dig(rules[0], "resourceNames")); got != "[tenant-postgres-1-ca]" {
		t.Errorf("the CA reader reaches %s, want [tenant-postgres-1-ca] only", got)
	}
	binding := renderedObject(t, tenant, "RoleBinding", "tenant-postgres-1-ca-reader")
	if binding == nil || dig(binding, "roleRef", "name") != "tenant-postgres-1-ca-reader" {
		t.Fatal("the CA reader's Role is not bound")
	}
	subjects := asSlice(dig(binding, "subjects"))
	if len(subjects) != 1 || dig(subjects[0], "kind") != "ServiceAccount" || dig(subjects[0], "name") != "tenant-postgres-1-ca-reader" {
		t.Errorf("the CA reader's Role is bound to %v, want its own ServiceAccount only", subjects)
	}
	store := renderedObject(t, tenant, "ClusterSecretStore", "tenant-postgres-1-ca-reader")
	if store == nil {
		t.Fatal("the tenant release renders no ClusterSecretStore for the CA reader")
	}
	if got := dig(store, "spec", "provider", "kubernetes", "auth", "serviceAccount", "name"); got != "tenant-postgres-1-ca-reader" {
		t.Errorf("the store authenticates as %v, want tenant-postgres-1-ca-reader", got)
	}
	if got := dig(store, "spec", "provider", "kubernetes", "remoteNamespace"); got != "loop-runtime-tenant-databases" {
		t.Errorf("the store reads namespace %v, want loop-runtime-tenant-databases", got)
	}

	service := renderStagingLoopdatabases(t)
	copy := renderedObject(t, service, "ExternalSecret", "tenant-postgres-1-ca")
	if copy == nil {
		t.Fatal("the loopdatabases release does not copy the tenant CA")
	}
	if got := dig(copy, "spec", "secretStoreRef", "name"); got != "tenant-postgres-1-ca-reader" {
		t.Errorf("the CA copy reads store %v, want tenant-postgres-1-ca-reader", got)
	}
	if dig(copy, "spec", "dataFrom") != nil {
		t.Error("the CA copy uses dataFrom, which would bring every key of the Secret")
	}
	data := asSlice(dig(copy, "spec", "data"))
	if len(data) != 1 || dig(data[0], "secretKey") != "ca.crt" || dig(data[0], "remoteRef", "property") != "ca.crt" {
		t.Errorf("the CA copy holds %v, want ca.crt alone", data)
	}
	for name, doc := range map[string]string{"tenant release": tenant, "loopdatabases release": service} {
		if strings.Contains(doc, "ca.key") {
			t.Errorf("the %s mentions ca.key", name)
		}
	}
}

func keysOf(m map[string]map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// The size cap (getloopscale/loop-databases#18): loopdatabases reads each tenant's plan limits
// from loop-runtime-api and posts its size events there, as the service account the API
// allows for both, with a token for the API's audience. The billing page is where the reasons
// send a customer, and the core Prometheus scrapes its counters.
func TestLoopdatabasesCapsDatabaseSizeThroughThePlatformAPI(t *testing.T) {
	for env, outputs := range map[string][]string{"staging": stagingOutputs, "preprod": preprodOutputs} {
		t.Run(env, func(t *testing.T) {
			doc := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", env, "loopdatabases", "infra/helm/data-plane-service", outputs...)
			deployment := renderedObject(t, doc, "Deployment", "loopdatabases")
			if deployment == nil {
				t.Fatal("the loopdatabases release renders no Deployment")
			}
			pod := dig(deployment, "spec", "template", "spec")
			if got := dig(pod, "serviceAccountName"); got != "loopdatabases" {
				t.Errorf("serviceAccountName = %v, want loopdatabases: loop-runtime-api allows system:serviceaccount:loop-runtime-data-plane:loopdatabases", got)
			}
			container := asSlice(dig(pod, "containers"))[0]
			values := map[string]string{}
			for _, e := range asSlice(dig(container, "env")) {
				v, _ := dig(e, "value").(string)
				values[dig(e, "name").(string)] = v
			}
			want := map[string]string{
				"LOOPDATABASES_PLATFORM_API_URL":        "http://loop-runtime-api.loop-runtime-system.svc.cluster.local:3001",
				"LOOPDATABASES_PLATFORM_API_TOKEN_PATH": "/var/run/secrets/loopscale/platform-api/token",
				"LOOPDATABASES_UPGRADE_URL":             "https://app." + env + ".getloopscale.com/billing",
			}
			for k, v := range want {
				if values[k] != v {
					t.Errorf("%s = %q, want %q", k, values[k], v)
				}
			}
			var audience any
			for _, v := range asSlice(dig(pod, "volumes")) {
				if dig(v, "name") == "token-platform-api" {
					audience = dig(asSlice(dig(v, "projected", "sources"))[0], "serviceAccountToken", "audience")
				}
			}
			if audience != "loop-runtime-api" {
				t.Errorf("the projected token is for %v, want loop-runtime-api", audience)
			}
			service := renderedObject(t, doc, "Service", "loopdatabases")
			if got := dig(service, "metadata", "annotations", "prometheus.io/path"); got != "/metrics" {
				t.Errorf("the Service asks to be scraped at %v, want /metrics", got)
			}
		})
	}
}
