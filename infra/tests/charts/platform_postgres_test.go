// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The platform's PostgreSQL (infra/helm/platform-postgres) is one CloudNativePG Cluster.
// These pin what a production database has to have whatever the environment sets: no
// plaintext connection, checksummed pages, memory and CPU it cannot be evicted for, and
// a network that admits only its clients. What an environment chooses (how many
// instances, how they replicate, a WAL volume) is pinned as a consequence of its values.

const platformPostgresBase = `
image: registry.example/postgresql:19.0
databases:
  - { name: looptrace, owner: looptrace, passwordSecret: looptrace-postgres-role }
`

func renderPlatformPostgres(t *testing.T, values string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(f, []byte(platformPostgresBase+values), 0o600); err != nil {
		t.Fatal(err)
	}
	return renderChart(t, uniqueChart(t, "platform-postgres"), "platform-postgres", nil, f)
}

func platformCluster(t *testing.T, values string) map[string]any {
	t.Helper()
	cluster := renderedObject(t, renderPlatformPostgres(t, values), "Cluster", "platform-postgres")
	if cluster == nil {
		t.Fatal("the chart renders no Cluster")
	}
	return cluster
}

func TestPlatformPostgres_RefusesConnectionsWithoutTLS(t *testing.T) {
	hba, _ := dig(platformCluster(t, ""), "spec", "postgresql", "pg_hba").([]any)

	// The operator appends `host all all all scram-sha-256` after these, which admits
	// plaintext. The first matching rule wins, so the pair below has to come first.
	want := []string{"hostssl all all all scram-sha-256", "hostnossl all all all reject"}
	if len(hba) != len(want) {
		t.Fatalf("pg_hba = %v, want %v", hba, want)
	}
	for i, rule := range want {
		if hba[i] != rule {
			t.Errorf("pg_hba[%d] = %v, want %q", i, hba[i], rule)
		}
	}
}

func TestPlatformPostgres_ChecksumsItsPages(t *testing.T) {
	if got := dig(platformCluster(t, ""), "spec", "bootstrap", "initdb", "dataChecksums"); got != true {
		t.Errorf("bootstrap.initdb.dataChecksums = %v, want true: PostgreSQL before 18 leaves it off", got)
	}
}

func TestPlatformPostgres_IsNotEvictableForItsResources(t *testing.T) {
	resources, _ := dig(platformCluster(t, ""), "spec", "resources").(map[string]any)
	requests, _ := resources["requests"].(map[string]any)
	limits, _ := resources["limits"].(map[string]any)
	for _, resource := range []string{"cpu", "memory"} {
		if requests[resource] == nil || requests[resource] != limits[resource] {
			t.Errorf("%s: requests %v, limits %v; equal values of both give the pod the Guaranteed class",
				resource, requests[resource], limits[resource])
		}
	}
}

func TestPlatformPostgres_SingleInstanceDoesNotBlockNodeDrains(t *testing.T) {
	cluster := platformCluster(t, "instances: 1\n")
	if got := dig(cluster, "spec", "enablePDB"); got != false {
		t.Errorf("enablePDB = %v with one instance: its budget allows no disruption, so no node could be drained", got)
	}
	if dig(cluster, "spec", "postgresql", "synchronous") != nil {
		t.Error("one instance has no standby to replicate to synchronously")
	}
}

func TestPlatformPostgres_ThreeInstancesSurviveAZoneAndLoseNoCommit(t *testing.T) {
	cluster := platformCluster(t, "instances: 3\n")

	if got := dig(cluster, "spec", "enablePDB"); got != true {
		t.Errorf("enablePDB = %v with three instances, want true", got)
	}
	if got := dig(cluster, "spec", "affinity", "topologyKey"); got != "topology.kubernetes.io/zone" {
		t.Errorf("instances spread over %v, want zones", got)
	}
	sync, _ := dig(cluster, "spec", "postgresql", "synchronous").(map[string]any)
	if sync["method"] != "any" || sync["number"] != 1 {
		t.Errorf("synchronous = %v, want a quorum of one standby", sync)
	}
	if sync["failoverQuorum"] != true {
		t.Errorf("synchronous.failoverQuorum = %v, want true: only a standby that holds every acknowledged commit is promoted", sync["failoverQuorum"])
	}
	if got := dig(cluster, "spec", "primaryUpdateMethod"); got != "switchover" {
		t.Errorf("primaryUpdateMethod = %v, want switchover: a standby is promoted before the primary restarts", got)
	}
}

func TestPlatformPostgres_KeepsWALOnItsOwnVolumeWhenSized(t *testing.T) {
	if dig(platformCluster(t, ""), "spec", "walStorage") != nil {
		t.Error("walStorage rendered with no size set")
	}
	cluster := platformCluster(t, "walStorage:\n  size: 2Gi\n")
	if got := dig(cluster, "spec", "walStorage", "size"); got != "2Gi" {
		t.Errorf("walStorage.size = %v, want 2Gi", got)
	}
}

func TestPlatformPostgres_AdmitsOnlyItsClientsTheOperatorAndTheScraper(t *testing.T) {
	policy := renderedObject(t, renderPlatformPostgres(t, ""), "NetworkPolicy", "platform-postgres")
	if policy == nil {
		t.Fatal("the chart renders no NetworkPolicy for the cluster's pods")
	}
	if got := dig(policy, "spec", "podSelector", "matchLabels", "cnpg.io/cluster"); got != "platform-postgres" {
		t.Errorf("the policy selects %v, want the cluster's pods", got)
	}
	raw := renderPlatformPostgres(t, "")
	for _, want := range []string{
		"kubernetes.io/metadata.name: cnpg-system",           // the operator: status and SQL
		"app.kubernetes.io/part-of: loop-runtime-data-plane", // the services that keep data here
		"kubernetes.io/metadata.name: monitoring",            // the metrics scraper
		"port: 8000", "port: 5432", "port: 9187",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("the NetworkPolicy lacks %q", want)
		}
	}
	types, _ := dig(policy, "spec", "policyTypes").([]any)
	if len(types) != 1 || types[0] != "Ingress" {
		t.Errorf("policyTypes = %v, want only Ingress: the pods reach the API server and the backup store", types)
	}
}

// Zone spread is a preference, so two instances can still land in one zone. The quorum
// then has to pick its standby from another zone, or one outage takes the primary and
// the only copy of its last commits.
func TestPlatformPostgres_SynchronousStandbyIsInAnotherZone(t *testing.T) {
	keys, _ := dig(platformCluster(t, "instances: 3\n"), "spec", "postgresql", "synchronous", "nodeFailureDomainKeys").([]any)
	if len(keys) != 1 || keys[0] != "topology.kubernetes.io/zone" {
		t.Errorf("synchronous.nodeFailureDomainKeys = %v, want the zone label", keys)
	}
}

func TestPlatformPostgres_ResizesWithoutRestartingTheInstance(t *testing.T) {
	if got := dig(platformCluster(t, ""), "spec", "resourcesUpdateStrategy"); got != "inPlace" {
		t.Errorf("resourcesUpdateStrategy = %v, want inPlace: a change of CPU or memory would restart the only instance", got)
	}
}

const platformPostgresBackupValues = `
backup:
  bucket: loop-runtime-test-postgres-backups
  roleArn: arn:aws:iam::000000000000:role/loop-runtime-test-core-platform-postgres
`

func TestPlatformPostgres_WithoutABucketRendersNoBackup(t *testing.T) {
	out := renderPlatformPostgres(t, "")
	for _, kind := range []string{"ObjectStore", "ScheduledBackup"} {
		if len(renderedObjectsOfKind(t, out, kind)) != 0 {
			t.Errorf("a %s rendered with no backup.bucket", kind)
		}
	}
	if dig(platformCluster(t, ""), "spec", "plugins") != nil {
		t.Error("the Cluster names a plugin with no backup.bucket")
	}
}

// The base backups and the WAL archive go to the bucket through the Barman Cloud plugin,
// which replaces the operator's own barmanObjectStore (removed in CloudNativePG 1.32).
func TestPlatformPostgres_ArchivesWALAndBacksUpToTheBucket(t *testing.T) {
	out := renderPlatformPostgres(t, platformPostgresBackupValues)

	store := renderedObject(t, out, "ObjectStore", "platform-postgres")
	if store == nil {
		t.Fatal("the chart renders no ObjectStore")
	}
	if got := dig(store, "spec", "configuration", "destinationPath"); got != "s3://loop-runtime-test-postgres-backups/" {
		t.Errorf("destinationPath = %v", got)
	}
	if got := dig(store, "spec", "retentionPolicy"); got != "30d" {
		t.Errorf("retentionPolicy = %v, want the default 30d", got)
	}

	cluster := renderedObject(t, out, "Cluster", "platform-postgres")
	plugins, _ := dig(cluster, "spec", "plugins").([]any)
	if len(plugins) != 1 {
		t.Fatalf("the Cluster names %d plugins, want 1", len(plugins))
	}
	plugin, _ := plugins[0].(map[string]any)
	if plugin["name"] != "barman-cloud.cloudnative-pg.io" || plugin["isWALArchiver"] != true {
		t.Errorf("plugin = %v, want the Barman Cloud plugin as the WAL archiver", plugin)
	}
	if got := dig(plugin, "parameters", "barmanObjectName"); got != "platform-postgres" {
		t.Errorf("the plugin reads the ObjectStore %v, want platform-postgres", got)
	}

	backup := renderedObject(t, out, "ScheduledBackup", "platform-postgres")
	if backup == nil {
		t.Fatal("the chart renders no ScheduledBackup")
	}
	if got := dig(backup, "spec", "method"); got != "plugin" {
		t.Errorf("ScheduledBackup method = %v, want plugin", got)
	}
	if got := dig(backup, "spec", "pluginConfiguration", "name"); got != "barman-cloud.cloudnative-pg.io" {
		t.Errorf("ScheduledBackup plugin = %v", got)
	}
	// Six fields, seconds first: five would be read as a different schedule.
	if schedule, _ := dig(backup, "spec", "schedule").(string); len(strings.Fields(schedule)) != 6 {
		t.Errorf("schedule %q does not have the six fields the operator reads", schedule)
	}
	if got := dig(backup, "spec", "immediate"); got != true {
		t.Errorf("immediate = %v: a new cluster would have no base backup until the first schedule", got)
	}
}

// No key is stored anywhere: the instances assume the role their service account names.
func TestPlatformPostgres_ReachesTheBucketAsItsRoleWithoutAKey(t *testing.T) {
	out := renderPlatformPostgres(t, platformPostgresBackupValues)

	cluster := renderedObject(t, out, "Cluster", "platform-postgres")
	annotations, _ := dig(cluster, "spec", "serviceAccountTemplate", "metadata", "annotations").(map[string]any)
	if got := annotations["eks.amazonaws.com/role-arn"]; got != "arn:aws:iam::000000000000:role/loop-runtime-test-core-platform-postgres" {
		t.Errorf("the instances' service account assumes %v", got)
	}
	store := renderedObject(t, out, "ObjectStore", "platform-postgres")
	credentials, _ := dig(store, "spec", "configuration", "s3Credentials").(map[string]any)
	if len(credentials) != 1 || credentials["inheritFromIAMRole"] != true {
		t.Errorf("s3Credentials = %v, want only inheritFromIAMRole", credentials)
	}
}

func TestPlatformPostgres_ABucketWithoutARoleIsRefused(t *testing.T) {
	f := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(f, []byte(platformPostgresBase+"backup:\n  bucket: some-bucket\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := renderChartE(t, uniqueChart(t, "platform-postgres"), "platform-postgres", nil, f)
	if err == nil || !strings.Contains(err.Error(), "backup.roleArn") {
		t.Errorf("render with a bucket and no role: err = %v, want one naming backup.roleArn", err)
	}
}

// Recovery builds the cluster from a server's backups in the bucket, up to a moment when
// one is given. The recovered cluster archives under another name: writing WAL over the
// archive it was recovered from would destroy the only way back.
func TestPlatformPostgres_RecoversFromTheBucket(t *testing.T) {
	cluster := platformCluster(t, platformPostgresBackupValues+`  serverName: platform-postgres-2
recovery:
  serverName: platform-postgres
  targetTime: "2026-11-26T12:00:00Z"
`)
	if dig(cluster, "spec", "bootstrap", "initdb") != nil {
		t.Error("a recovered cluster still bootstraps with initdb")
	}
	if got := dig(cluster, "spec", "bootstrap", "recovery", "source"); got != "recovery" {
		t.Errorf("bootstrap.recovery.source = %v", got)
	}
	if got := dig(cluster, "spec", "bootstrap", "recovery", "recoveryTarget", "targetTime"); got != "2026-11-26T12:00:00Z" {
		t.Errorf("recoveryTarget.targetTime = %v", got)
	}
	external, _ := dig(cluster, "spec", "externalClusters").([]any)
	if len(external) != 1 {
		t.Fatalf("externalClusters has %d entries, want 1", len(external))
	}
	source, _ := external[0].(map[string]any)
	if got := dig(source, "plugin", "parameters", "serverName"); got != "platform-postgres" {
		t.Errorf("the cluster recovers from server %v, want platform-postgres", got)
	}
	plugins, _ := dig(cluster, "spec", "plugins").([]any)
	own, _ := plugins[0].(map[string]any)
	if got := dig(own, "parameters", "serverName"); got != "platform-postgres-2" {
		t.Errorf("the recovered cluster archives as %v, want platform-postgres-2", got)
	}
}

func TestPlatformPostgres_RecoveryOverItsOwnArchiveIsRefused(t *testing.T) {
	f := filepath.Join(t.TempDir(), "values.yaml")
	values := platformPostgresBase + platformPostgresBackupValues + "recovery:\n  serverName: platform-postgres\n"
	if err := os.WriteFile(f, []byte(values), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := renderChartE(t, uniqueChart(t, "platform-postgres"), "platform-postgres", nil, f)
	if err == nil || !strings.Contains(err.Error(), "backup.serverName") {
		t.Errorf("recovery from the server the cluster archives as: err = %v, want one naming backup.serverName", err)
	}
}

// A service's migrations run as the database's owner, who is not a superuser and so cannot
// create an extension that is not trusted (vector is one). The operator creates the
// extensions a database declares.
func TestPlatformPostgres_CreatesTheExtensionsADatabaseDeclares(t *testing.T) {
	out := renderPlatformPostgres(t, `
  - { name: loopmem, owner: loopmem, passwordSecret: loopmem-postgres-role, extensions: [vector] }
`)
	db := renderedObject(t, out, "Database", "platform-postgres-loopmem")
	if db == nil {
		t.Fatal("the chart renders no Database for loopmem")
	}
	extensions, _ := dig(db, "spec", "extensions").([]any)
	if len(extensions) != 1 {
		t.Fatalf("spec.extensions = %v, want the one declared", extensions)
	}
	extension, _ := extensions[0].(map[string]any)
	if extension["name"] != "vector" || extension["ensure"] != "present" {
		t.Errorf("spec.extensions[0] = %v, want vector present", extension)
	}

	if got := dig(renderedObject(t, out, "Database", "platform-postgres-looptrace"), "spec", "extensions"); got != nil {
		t.Errorf("a database that declares no extension renders %v", got)
	}
}

// A service that serves requests as a role other than the database's owner declares it.
// The operator creates it as it creates the owner: able to log in, nothing more.
func TestPlatformPostgres_CreatesTheRolesADatabaseDeclares(t *testing.T) {
	cluster := renderedObject(t, renderPlatformPostgres(t, `
  - name: loopmem
    owner: loopmem
    passwordSecret: loopmem-postgres-role
    roles:
      - { name: loopmem_app, passwordSecret: loopmem-app-postgres-role }
`), "Cluster", "platform-postgres")
	roles, _ := dig(cluster, "spec", "managed", "roles").([]any)

	secrets := map[string]any{}
	for _, r := range roles {
		role, _ := r.(map[string]any)
		name, _ := role["name"].(string)
		secrets[name] = dig(role, "passwordSecret", "name")
		if role["login"] != true || role["ensure"] != "present" {
			t.Errorf("role %s = %v, want a present login role", name, role)
		}
		for _, privilege := range []string{"superuser", "bypassrls", "createrole", "createdb"} {
			if role[privilege] == true {
				t.Errorf("role %s is granted %s", name, privilege)
			}
		}
	}
	want := map[string]any{
		"looptrace":   "looptrace-postgres-role",
		"loopmem":     "loopmem-postgres-role",
		"loopmem_app": "loopmem-app-postgres-role",
	}
	if len(secrets) != len(want) {
		t.Fatalf("managed roles = %v, want %v", secrets, want)
	}
	for name, secret := range want {
		if secrets[name] != secret {
			t.Errorf("role %s reads its password from %v, want %v", name, secrets[name], secret)
		}
	}
}

// A role that has to act as the owner on some objects (looptrace_worker drops partitions of
// spans, which only the owner may) is made a member of the roles it lists in inRoles. A
// role that lists none is a member of nothing.
func TestPlatformPostgres_MakesARoleAMemberOfTheRolesItDeclares(t *testing.T) {
	cluster := renderedObject(t, renderPlatformPostgres(t, `
  - name: loopmem
    owner: loopmem
    passwordSecret: loopmem-postgres-role
    roles:
      - { name: loopmem_app, passwordSecret: loopmem-app-postgres-role }
      - { name: loopmem_worker, passwordSecret: loopmem-worker-postgres-role, inRoles: [loopmem] }
`), "Cluster", "platform-postgres")
	memberships := map[string]any{}
	roles, _ := dig(cluster, "spec", "managed", "roles").([]any)
	for _, r := range roles {
		role, _ := r.(map[string]any)
		name, _ := role["name"].(string)
		memberships[name] = role["inRoles"]
	}
	if got, ok := memberships["loopmem_worker"].([]any); !ok || len(got) != 1 || got[0] != "loopmem" {
		t.Errorf("loopmem_worker inRoles = %v, want [loopmem]", memberships["loopmem_worker"])
	}
	if got := memberships["loopmem_app"]; got != nil {
		t.Errorf("loopmem_app inRoles = %v, want none", got)
	}
}

const platformPostgresSessionBackupValues = platformPostgresBase + `
backup:
  bucket: loop-runtime-test-postgres-backups
  path: platform-postgres
  region: us-east-1
  retention: ""
  credentialsSecret: platform-postgres-backup-credentials
`

// Off AWS the instances have no role to assume (prod-host): they reach the bucket with the
// short-lived session another process keeps writing into a Secret, under the one prefix that
// session may write, and leave deletes to the bucket's own lifecycle.
func TestPlatformPostgres_ReachesTheBucketWithASessionFromASecret(t *testing.T) {
	out := renderPlatformPostgres(t, platformPostgresSessionBackupValues)

	store := renderedObject(t, out, "ObjectStore", "platform-postgres")
	if store == nil {
		t.Fatal("the chart renders no ObjectStore")
	}
	if got := dig(store, "spec", "configuration", "destinationPath"); got != "s3://loop-runtime-test-postgres-backups/platform-postgres/" {
		t.Errorf("destinationPath = %v, want the platform-postgres/ prefix", got)
	}
	if got := dig(store, "spec", "configuration", "endpointURL"); got != "https://s3.us-east-1.amazonaws.com" {
		t.Errorf("endpointURL = %v, want the regional S3 endpoint", got)
	}
	if got, ok := dig(store, "spec").(map[string]any)["retentionPolicy"]; ok {
		t.Errorf("retentionPolicy = %v, want none: the session may delete nothing", got)
	}
	credentials, _ := dig(store, "spec", "configuration", "s3Credentials").(map[string]any)
	for field, key := range map[string]string{
		"accessKeyId":     "ACCESS_KEY_ID",
		"secretAccessKey": "ACCESS_SECRET_KEY",
		"sessionToken":    "ACCESS_SESSION_TOKEN",
	} {
		if dig(credentials, field, "name") != "platform-postgres-backup-credentials" || dig(credentials, field, "key") != key {
			t.Errorf("s3Credentials.%s = %v, want key %s of platform-postgres-backup-credentials", field, credentials[field], key)
		}
	}
	if _, ok := credentials["inheritFromIAMRole"]; ok {
		t.Error("s3Credentials inherits an IAM role, and the instances have none")
	}
	cluster := renderedObject(t, out, "Cluster", "platform-postgres")
	if dig(cluster, "spec", "serviceAccountTemplate") != nil {
		t.Error("the instances' service account names a role, with no role to assume")
	}
}

func TestPlatformPostgres_ARoleAndASessionSecretTogetherAreRefused(t *testing.T) {
	f := filepath.Join(t.TempDir(), "values.yaml")
	values := platformPostgresBackupValues + "  credentialsSecret: platform-postgres-backup-credentials\n"
	if err := os.WriteFile(f, []byte(values), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := renderChartE(t, uniqueChart(t, "platform-postgres"), "platform-postgres", nil, f)
	if err == nil || !strings.Contains(err.Error(), "backup.credentialsSecret") {
		t.Errorf("render with a role and a session Secret: err = %v, want one naming backup.credentialsSecret", err)
	}
}
