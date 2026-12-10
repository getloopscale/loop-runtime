// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"
)

// A data-plane service can use a database it does not run: on staging the platform's
// CloudNativePG cluster (infra/helm/platform-postgres) owns the database and the role.
// With postgres.external set the chart renders no PostgreSQL of its own and points the
// service at the host it was given.

const externalPostgresValues = `
image:
  repository: registry.example/looptrace
  tag: "0123456789abcdef0123456789abcdef01234567"
port: 4318
healthPath: /v1/healthz
existingSecret: looptrace
env:
  LOOPTRACE_PORT: "4318"
postgres:
  image: registry.example/postgres:16
  database: looptrace
  user: looptrace
  uriEnv: LOOPTRACE_PG_URI
  dataPath: /var/lib/postgresql/data
  storage: 1Gi
  external:
    host: platform-postgres-rw.loop-runtime-data-plane.svc.cluster.local
    port: 5432
`

func TestDataPlaneService_ExternalPostgresRendersNoDatabase(t *testing.T) {
	docs := renderDataPlane(t, externalPostgresValues)
	for _, d := range docs {
		if d.obj.Kind == "StatefulSet" {
			t.Errorf("rendered StatefulSet %q: with postgres.external the chart must not run a PostgreSQL", d.obj.Metadata.Name)
		}
		if d.obj.Kind == "Service" && strings.HasSuffix(d.obj.Metadata.Name, "-postgres") {
			t.Errorf("rendered Service %q for a PostgreSQL the chart does not run", d.obj.Metadata.Name)
		}
	}
}

func TestDataPlaneService_ExternalPostgresPointsTheServiceAtTheHost(t *testing.T) {
	docs := renderDataPlane(t, externalPostgresValues)
	w := asWorkload(t, findDoc(t, docs, "Deployment", "loop-runtime-memory"))

	const want = "postgres://looptrace:$(POSTGRES_PASSWORD)@platform-postgres-rw.loop-runtime-data-plane.svc.cluster.local:5432/looptrace"
	var got string
	for _, e := range w.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "LOOPTRACE_PG_URI" {
			got = e.Value
		}
	}
	if got != want {
		t.Errorf("LOOPTRACE_PG_URI = %q, want %q", got, want)
	}

	wait := w.Spec.Template.Spec.InitContainers[0]
	if cmd := strings.Join(wait.Command, " "); !strings.Contains(cmd, "-h platform-postgres-rw.loop-runtime-data-plane.svc.cluster.local -p 5432") {
		t.Errorf("wait-for-postgres waits on the wrong address: %s", cmd)
	}
}

func TestDataPlaneService_ExternalPostgresHonoursThePort(t *testing.T) {
	docs := renderDataPlane(t, strings.Replace(externalPostgresValues, "port: 5432", "port: 6432", 1))
	w := asWorkload(t, findDoc(t, docs, "Deployment", "loop-runtime-memory"))
	for _, e := range w.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "LOOPTRACE_PG_URI" && !strings.Contains(e.Value, ":6432/looptrace") {
			t.Errorf("LOOPTRACE_PG_URI ignores postgres.external.port: %q", e.Value)
		}
	}
}

func TestDataPlaneService_WithoutExternalPostgresStillRunsItsOwn(t *testing.T) {
	docs := renderDataPlane(t, dataPlaneValues)
	findDoc(t, docs, "StatefulSet", "loop-runtime-memory-postgres")
	findDoc(t, docs, "Service", "loop-runtime-memory-postgres")
}

// On an installation whose secrets live in a secret store, the chart asks External Secrets
// for the Secret it reads, and for the basic-auth Secret the platform's PostgreSQL reads
// the role's password from. Both come from the same property, so the role and the service
// cannot disagree about the password.

const externalSecretValues = externalPostgresValues + `
externalSecret:
  store: aws-secrets-manager
  remoteKey: loop-runtime/staging/platform
  keys:
    postgres-password: looptrace-db-password
    admin-bootstrap-token: looptrace-admin-bootstrap-token
  postgresRoleSecret: looptrace-postgres-role
`

func TestDataPlaneService_ExternalSecretWritesTheServiceSecret(t *testing.T) {
	docs := renderDataPlane(t, externalSecretValues)
	d := findDoc(t, docs, "ExternalSecret", "looptrace")
	for _, want := range []string{
		"name: aws-secrets-manager",
		"key: loop-runtime/staging/platform",
		"secretKey: postgres-password",
		"property: looptrace-db-password",
		"secretKey: admin-bootstrap-token",
		"property: looptrace-admin-bootstrap-token",
	} {
		if !strings.Contains(d.raw, want) {
			t.Errorf("ExternalSecret looptrace lacks %q:\n%s", want, d.raw)
		}
	}
}

func TestDataPlaneService_ExternalSecretWritesThePostgresRoleSecret(t *testing.T) {
	docs := renderDataPlane(t, externalSecretValues)
	d := findDoc(t, docs, "ExternalSecret", "looptrace-postgres-role")
	for _, want := range []string{
		"type: kubernetes.io/basic-auth",
		"username: \"looptrace\"",
		"property: looptrace-db-password",
	} {
		if !strings.Contains(d.raw, want) {
			t.Errorf("ExternalSecret looptrace-postgres-role lacks %q:\n%s", want, d.raw)
		}
	}
}

func TestDataPlaneService_NoExternalSecretByDefault(t *testing.T) {
	for _, d := range renderDataPlane(t, dataPlaneValues) {
		if d.obj.Kind == "ExternalSecret" {
			t.Errorf("rendered ExternalSecret %q without externalSecret.store", d.obj.Metadata.Name)
		}
	}
}

// A private image needs a registry login in the service's namespace. Several releases of
// this chart share that namespace, so the chart only names the Secret: another release
// writes it (on staging, aws-secrets-manager), and a release of this chart that wrote one
// too would fail on Helm's ownership check.
func TestDataPlaneService_PodsPullWithTheNamedSecretAndTheChartWritesNone(t *testing.T) {
	docs := renderDataPlane(t, externalSecretValues+`imagePullSecrets:
  - name: ghcr-pull
`)
	for _, d := range docs {
		if d.obj.Kind == "ExternalSecret" && d.obj.Metadata.Name == "ghcr-pull" {
			t.Errorf("the chart rendered the pull Secret ghcr-pull it only names:\n%s", d.raw)
		}
	}
	dep := findDoc(t, docs, "Deployment", "loop-runtime-memory")
	if !strings.Contains(dep.raw, "imagePullSecrets:\n        - name: ghcr-pull") {
		t.Errorf("the Deployment does not pull with ghcr-pull:\n%s", dep.raw)
	}
}

func TestDataPlaneService_RefusesToWriteAPullSecret(t *testing.T) {
	_, err := renderDataPlaneE(t, externalSecretValues+`  imagePull:
    secretName: ghcr-pull
    remoteKey: loop-runtime/staging/ghcr-pull
    registry: ghcr.io
`)
	if err == nil {
		t.Error("the chart accepted externalSecret.imagePull: a release could write a pull Secret another release of the namespace owns")
	}
}

func TestDataPlaneService_NoImagePullSecretByDefault(t *testing.T) {
	dep := findDoc(t, renderDataPlane(t, externalSecretValues), "Deployment", "loop-runtime-memory")
	if strings.Contains(dep.raw, "imagePullSecrets") {
		t.Errorf("the Deployment names a pull secret nothing writes:\n%s", dep.raw)
	}
}

// The platform's PostgreSQL refuses a plaintext connection, so a service that uses it
// names the Secret holding the CA that signed its certificate: the chart mounts it and
// asks the driver to verify the certificate and the host name against it.
var externalPostgresTLSValues = strings.Replace(externalSecretValues,
	"    port: 5432\n", "    port: 5432\n    caSecret: platform-postgres-ca\n", 1)

func TestDataPlaneService_ExternalPostgresVerifiesTheServerAgainstItsCA(t *testing.T) {
	docs := renderDataPlane(t, externalPostgresTLSValues)
	dep := findDoc(t, docs, "Deployment", "loop-runtime-memory")
	w := asWorkload(t, dep)

	var uri string
	for _, e := range w.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "LOOPTRACE_PG_URI" {
			uri = e.Value
		}
	}
	if !strings.HasSuffix(uri, "/looptrace?sslmode=verify-full&sslrootcert=/etc/postgres-ca/ca.crt") {
		t.Errorf("LOOPTRACE_PG_URI does not verify the server: %q", uri)
	}
	for _, want := range []string{
		"secretName: platform-postgres-ca",
		"mountPath: /etc/postgres-ca",
	} {
		if !strings.Contains(dep.raw, want) {
			t.Errorf("the Deployment lacks %q", want)
		}
	}
}

func TestDataPlaneService_ExternalPostgresWithoutACAKeepsThePlainURI(t *testing.T) {
	dep := findDoc(t, renderDataPlane(t, externalSecretValues), "Deployment", "loop-runtime-memory")
	if strings.Contains(dep.raw, "sslmode") || strings.Contains(dep.raw, "postgres-ca") {
		t.Errorf("TLS settings rendered with no postgres.external.caSecret:\n%s", dep.raw)
	}
}

// The operator applies a changed password at once only to a Secret carrying this label;
// without it the role keeps the old password until the operator's cache is refreshed.
func TestDataPlaneService_PostgresRoleSecretAsksTheOperatorToReload(t *testing.T) {
	d := findDoc(t, renderDataPlane(t, externalSecretValues), "ExternalSecret", "looptrace-postgres-role")
	if !strings.Contains(d.raw, `cnpg.io/reload: "true"`) {
		t.Errorf("the role Secret lacks the cnpg.io/reload label:\n%s", d.raw)
	}
}

// A Service named after the product makes Kubernetes inject <NAME>_PORT=tcp://... into
// every pod of the namespace, which is the variable the product reads its port from.
func TestDataPlaneService_PodsTakeNoServiceLinks(t *testing.T) {
	dep := findDoc(t, renderDataPlane(t, dataPlaneValues), "Deployment", "loop-runtime-memory")
	if !strings.Contains(dep.raw, "enableServiceLinks: false") {
		t.Errorf("the pod takes service links:\n%s", dep.raw)
	}
}

// A service that serves requests as roles of its own (postgres.roles) has them created by
// an init container when the chart runs the database: its user is that server's
// superuser. On a database the chart does not run the user is a plain owner, who cannot
// create a role, so whoever runs the database creates them (platform-postgres
// databases[].roles) and the chart writes the Secret each password is read from.

const externalRolesValues = `
image:
  repository: registry.example/loopmem
  tag: "0123456789abcdef0123456789abcdef01234567"
port: 8080
healthPath: /v1/health
existingSecret: loopmem
externalSecret:
  store: aws-secrets-manager
  remoteKey: loop-runtime/staging/platform
  keys:
    postgres-password: loopmem-db-password
    app-role-password: loopmem-app-db-password
  postgresRoleSecret: loopmem-postgres-role
postgres:
  image: registry.example/postgres:16
  database: loopmem
  user: loopmem
  uriEnv: LOOPMEM_MIGRATE_PG_URI
  roles:
    - { name: loopmem_app, uriEnv: LOOPMEM_PG_URI, passwordKey: app-role-password, roleSecret: loopmem-app-postgres-role }
  external:
    host: platform-postgres-rw.loop-runtime-data-plane.svc.cluster.local
    port: 5432
`

func initContainerNames(t *testing.T, d workloadDoc) []string {
	t.Helper()
	var names []string
	for _, c := range asWorkload(t, d).Spec.Template.Spec.InitContainers {
		names = append(names, c.Name)
	}
	return names
}

func TestDataPlaneService_ExternalPostgresLeavesTheRolesToWhoeverRunsIt(t *testing.T) {
	docs := renderDataPlane(t, externalRolesValues)
	dep := findDoc(t, docs, "Deployment", "loop-runtime-memory")
	for _, name := range initContainerNames(t, dep) {
		if name == "ensure-roles" {
			t.Error("the pod creates roles on a database whose owner cannot create one")
		}
	}

	const want = "postgres://loopmem_app:$(LOOPMEM_APP_PASSWORD)@platform-postgres-rw.loop-runtime-data-plane.svc.cluster.local:5432/loopmem"
	var got string
	for _, e := range asWorkload(t, dep).Spec.Template.Spec.Containers[0].Env {
		if e.Name == "LOOPMEM_PG_URI" {
			got = e.Value
		}
	}
	if got != want {
		t.Errorf("LOOPMEM_PG_URI = %q, want %q", got, want)
	}
}

func TestDataPlaneService_OwnPostgresCreatesTheRoles(t *testing.T) {
	values := strings.Replace(externalRolesValues, "    host: platform-postgres-rw.loop-runtime-data-plane.svc.cluster.local\n", "    host: \"\"\n", 1)
	dep := findDoc(t, renderDataPlane(t, values), "Deployment", "loop-runtime-memory")
	for _, name := range initContainerNames(t, dep) {
		if name == "ensure-roles" {
			return
		}
	}
	t.Error("the pod does not create the roles on the database the chart runs")
}

func TestDataPlaneService_ExternalSecretWritesASecretForEachRole(t *testing.T) {
	d := findDoc(t, renderDataPlane(t, externalRolesValues), "ExternalSecret", "loopmem-app-postgres-role")
	for _, want := range []string{
		"type: kubernetes.io/basic-auth",
		"username: \"loopmem_app\"",
		"property: loopmem-app-db-password",
		`cnpg.io/reload: "true"`,
	} {
		if !strings.Contains(d.raw, want) {
			t.Errorf("ExternalSecret loopmem-app-postgres-role lacks %q:\n%s", want, d.raw)
		}
	}
}

// The operator creates a database whose PUBLIC may not connect: its ACL names the owner
// and the metrics exporter alone (measured on staging, 2026-11-30). A role the service
// serves as is neither, so it is refused with "permission denied for database" until the
// owner grants it CONNECT. The owner does that before anything else connects as the role.
func TestDataPlaneService_ExternalPostgresGrantsItsRolesConnect(t *testing.T) {
	dep := findDoc(t, renderDataPlane(t, externalRolesValues), "Deployment", "loop-runtime-memory")
	w := asWorkload(t, dep)

	inits := w.Spec.Template.Spec.InitContainers
	position := map[string]int{}
	for i, c := range inits {
		position[c.Name] = i
	}
	grant, ok := position["grant-connect"]
	if !ok {
		t.Fatalf("the pod has no grant-connect init container, only %v", initContainerNames(t, dep))
	}
	if wait, ok := position["wait-for-postgres"]; !ok || wait > grant {
		t.Errorf("grant-connect runs before the database is waited for: %v", initContainerNames(t, dep))
	}
	script := strings.Join(inits[grant].Command, " ")
	for _, want := range []string{
		"-U loopmem ", "-d loopmem",
		`GRANT CONNECT ON DATABASE "loopmem" TO "loopmem_app"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("grant-connect lacks %q:\n%s", want, script)
		}
	}
}

func TestDataPlaneService_GrantConnectVerifiesTheServerAsTheServiceDoes(t *testing.T) {
	values := strings.Replace(externalRolesValues, "    port: 5432\n", "    port: 5432\n    caSecret: platform-postgres-ca\n", 1)
	dep := findDoc(t, renderDataPlane(t, values), "Deployment", "loop-runtime-memory")
	a := strings.Index(dep.raw, "- name: grant-connect")
	if a < 0 {
		t.Fatal("the pod has no grant-connect init container")
	}
	grant := dep.raw[a:strings.Index(dep.raw, "containers:\n")]
	for _, want := range []string{"verify-full", "/etc/postgres-ca/ca.crt", "mountPath: /etc/postgres-ca"} {
		if !strings.Contains(grant, want) {
			t.Errorf("grant-connect lacks %q:\n%s", want, grant)
		}
	}
}

// Without roles there is nobody to grant, and on the database the chart runs PUBLIC connects.
func TestDataPlaneService_GrantsConnectOnlyToRolesOnAnExternalPostgres(t *testing.T) {
	own := strings.Replace(externalRolesValues, "    host: platform-postgres-rw.loop-runtime-data-plane.svc.cluster.local\n", "    host: \"\"\n", 1)
	for name, values := range map[string]string{"no roles": externalSecretValues, "own database": own} {
		dep := findDoc(t, renderDataPlane(t, values), "Deployment", "loop-runtime-memory")
		for _, c := range initContainerNames(t, dep) {
			if c == "grant-connect" {
				t.Errorf("%s: the pod renders grant-connect", name)
			}
		}
	}
}
