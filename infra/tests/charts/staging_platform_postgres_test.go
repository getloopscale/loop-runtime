// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// Staging runs the platform's own PostgreSQL for data-plane services on CloudNativePG:
// one Cluster on the core cluster. RDS stays the control plane's database. The other
// environments do not turn it on, so they render nothing of it.

func TestStaging_PlatformPostgresRendersOneClusterOnAPinnedImage(t *testing.T) {
	out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "platform-postgres",
		"infra/helm/platform-postgres", helmfileCoreEnv...)

	clusters := renderedObjectsOfKind(t, out, "Cluster")
	if len(clusters) != 1 {
		t.Fatalf("staging renders %d CloudNativePG Clusters, want 1", len(clusters))
	}
	cluster := clusters[0]
	if got := dig(cluster, "metadata", "namespace"); got != nil && got != "loop-runtime-data-plane" {
		t.Errorf("Cluster namespace = %v, want loop-runtime-data-plane", got)
	}
	image, _ := dig(cluster, "spec", "imageName").(string)
	if !regexp.MustCompile(`^ghcr\.io/cloudnative-pg/postgresql:19\.\d+[a-z-]*@sha256:[0-9a-f]{64}$`).MatchString(image) {
		t.Errorf("Cluster image %q is not a PostgreSQL 19 release pinned by digest", image)
	}
	// The instances and the quorum: TestPlatformPostgresRunsASynchronousQuorum.
}

// releaseRow is one release as `helmfile list` reports it for an environment.
type releaseRow struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Chart     string `json:"chart"`
	Installed bool   `json:"installed"`
	Version   string `json:"version"`
}

func releaseInEnvironment(t *testing.T, env, release string) releaseRow {
	t.Helper()
	out := helmfileRun(t, helmfileCoreEnv,
		"-f", "infra/helmfile/core.helmfile.yaml.gotmpl", "-e", env, "list", "--output=json")
	var rows []releaseRow
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("decode helmfile list output: %v\n%s", err, truncate(out, 500))
	}
	for _, row := range rows {
		if row.Name == release {
			return row
		}
	}
	t.Fatalf("helmfile list -e %s has no release %q", env, release)
	return releaseRow{}
}

func TestOtherEnvironments_DoNotInstallPlatformPostgres(t *testing.T) {
	for _, env := range []string{"dev", "prod", "standalone"} {
		for _, release := range []string{"cloudnative-pg", "platform-postgres"} {
			if releaseInEnvironment(t, env, release).Installed {
				t.Errorf("%s installs %s; only staging turns platformPostgres on", env, release)
			}
		}
	}
}

// looptrace is the one data-plane service staging runs. Its release and its database are
// turned on together: the release writes the Secret the database role's password is read
// from, and the service connects as that role.
func TestStaging_RunsLooptraceOnThePlatformPostgres(t *testing.T) {
	if !releaseInEnvironment(t, "staging", "looptrace").Installed {
		t.Fatal("staging does not install the looptrace release")
	}

	service := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "looptrace",
		"infra/helm/data-plane-service", stagingOutputs...)
	deployment := renderedObject(t, service, "Deployment", "looptrace")
	if deployment == nil {
		t.Fatal("the looptrace release renders no Deployment")
	}
	if len(renderedObjectsOfKind(t, service, "StatefulSet")) != 0 {
		t.Error("the looptrace release runs a PostgreSQL of its own; staging keeps its data on platform-postgres")
	}
	if renderedObject(t, service, "ExternalSecret", "looptrace-postgres-role") == nil {
		t.Error("the looptrace release does not write the Secret its database role reads")
	}

	database := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "platform-postgres",
		"infra/helm/platform-postgres", stagingOutputs...)
	db := renderedObject(t, database, "Database", "platform-postgres-looptrace")
	if db == nil {
		t.Fatal("platform-postgres renders no Database for looptrace")
	}
	if got := dig(db, "spec", "owner"); got != "looptrace" {
		t.Errorf("the looptrace database is owned by %v, want looptrace", got)
	}
}

// Staging backs the platform's PostgreSQL up to the bucket and as the role infra-live
// declares for it (storage/s3 postgres-backups, identity/core-platform-postgres). The
// names are built from the environment's own, as every bucket and role is.
func TestStaging_PlatformPostgresBacksUpToItsBucketAsItsRole(t *testing.T) {
	out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "platform-postgres",
		"infra/helm/platform-postgres", helmfileCoreEnv...)

	store := renderedObject(t, out, "ObjectStore", "platform-postgres")
	if store == nil {
		t.Fatal("staging renders no ObjectStore for platform-postgres")
	}
	if got := dig(store, "spec", "configuration", "destinationPath"); got != "s3://loop-runtime-staging-postgres-backups-000000000000/" {
		t.Errorf("destinationPath = %v", got)
	}
	cluster := renderedObject(t, out, "Cluster", "platform-postgres")
	role := dig(cluster, "spec", "serviceAccountTemplate", "metadata", "annotations", "eks.amazonaws.com/role-arn")
	if role != "arn:aws:iam::000000000000:role/loop-runtime-staging-core-platform-postgres" {
		t.Errorf("the instances assume %v", role)
	}
	if renderedObject(t, out, "ScheduledBackup", "platform-postgres") == nil {
		t.Error("staging renders no ScheduledBackup for platform-postgres")
	}
}

// The plugin serves the operator over mutual TLS with certificates cert-manager issues,
// and has to be in the operator's namespace.
func TestStaging_InstallsTheBarmanCloudPluginBesideTheOperator(t *testing.T) {
	row := releaseInEnvironment(t, "staging", "plugin-barman-cloud")
	if !row.Installed {
		t.Error("staging does not install the plugin-barman-cloud release")
	}
	if row.Namespace != "cnpg-system" {
		t.Errorf("plugin-barman-cloud is in %q, want cnpg-system, the operator's namespace", row.Namespace)
	}
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(row.Version) {
		t.Errorf("the plugin-barman-cloud chart version is %q, want an exact version", row.Version)
	}
	for _, env := range []string{"dev", "prod", "standalone"} {
		if releaseInEnvironment(t, env, "plugin-barman-cloud").Installed {
			t.Errorf("%s installs plugin-barman-cloud; only staging turns platformPostgres on", env)
		}
	}
}

// The looptrace release writes its Secrets through ExternalSecret objects, which exist
// only after the External Secrets controller installed its CRDs and the store release
// created the SecretStore. Without the ordering, helmfile installs the releases in one
// wave and looptrace fails on a cluster built from nothing whenever it gets there first.
func TestStaging_InstallsLooptraceAfterTheSecretStore(t *testing.T) {
	out := helmfileRun(t, append(append([]string{}, helmfileCoreEnv...), stagingOutputs...),
		"-f", "infra/helmfile/core.helmfile.yaml.gotmpl", "-e", "staging", upstreamCharts[0], upstreamCharts[1], "build")

	var state struct {
		Releases []struct {
			Name  string   `json:"name"`
			Needs []string `json:"needs"`
		} `json:"releases"`
	}
	for _, doc := range strings.Split(out, "\n---") {
		if !strings.Contains(doc, "releases:") {
			continue
		}
		if err := yaml.Unmarshal([]byte(doc), &state); err != nil {
			t.Fatalf("decode helmfile build output: %v\n%s", err, truncate(doc, 500))
		}
	}
	for _, release := range state.Releases {
		if release.Name != "looptrace" {
			continue
		}
		for _, need := range release.Needs {
			// helmfile build prefixes a need with the release's kube context.
			if strings.HasSuffix(need, "external-secrets/aws-secrets-manager") {
				return
			}
		}
		t.Fatalf("looptrace needs %v, want external-secrets/aws-secrets-manager among them", release.Needs)
	}
	t.Fatal("helmfile build -e staging has no looptrace release")
}

// loopmem and looprag keep their data on platform-postgres as looptrace does, and differ
// from it in two ways the database has to provide. Both store embeddings, so the operator
// creates the vector extension, which their owner could not. And both serve requests as
// roles other than the owner, which the operator creates, because the owner cannot.
func TestStaging_RunsLoopmemAndLoopragOnThePlatformPostgres(t *testing.T) {
	database := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "platform-postgres",
		"infra/helm/platform-postgres", stagingOutputs...)
	cluster := renderedObject(t, database, "Cluster", "platform-postgres")
	managed := map[string]string{}
	roles, _ := dig(cluster, "spec", "managed", "roles").([]any)
	for _, r := range roles {
		name, _ := dig(r.(map[string]any), "name").(string)
		secret, _ := dig(r.(map[string]any), "passwordSecret", "name").(string)
		managed[name] = secret
	}

	for service, serving := range map[string][]string{
		"loopmem":    {"loopmem_app", "loopmem_worker"},
		"looprag":    {"rag_app", "rag_worker"},
		"loopskills": {"loopskills_api", "loopskills_worker"},
	} {
		if !releaseInEnvironment(t, "staging", service).Installed {
			t.Errorf("staging does not install the %s release", service)
			continue
		}
		db := renderedObject(t, database, "Database", "platform-postgres-"+service)
		if db == nil {
			t.Errorf("platform-postgres renders no Database for %s", service)
			continue
		}
		extensions, _ := dig(db, "spec", "extensions").([]any)
		if len(extensions) != 1 || dig(extensions[0].(map[string]any), "name") != "vector" {
			t.Errorf("the %s database declares the extensions %v, want vector", service, extensions)
		}

		release := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", service,
			"infra/helm/data-plane-service", stagingOutputs...)
		if len(renderedObjectsOfKind(t, release, "StatefulSet")) != 0 {
			t.Errorf("the %s release runs a PostgreSQL of its own", service)
		}
		if strings.Contains(release, "name: ensure-roles") {
			t.Errorf("the %s release creates roles as an owner who cannot create one", service)
		}
		// Every role the operator creates reads its password from a Secret, and the
		// release is the one writer of each.
		for _, role := range append([]string{service}, serving...) {
			secret := managed[role]
			if secret == "" {
				t.Errorf("platform-postgres does not create the role %s", role)
				continue
			}
			if renderedObject(t, release, "ExternalSecret", secret) == nil {
				t.Errorf("the %s release does not write %s, the Secret the role %s reads its password from", service, secret, role)
			}
		}
	}
}

// The minimal image ships no extension beyond PostgreSQL's own. A Database that declares
// one the image lacks never reconciles, so the environment runs an image that ships them.
func TestStaging_PlatformPostgresImageShipsTheExtensionsItsDatabasesDeclare(t *testing.T) {
	out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "platform-postgres",
		"infra/helm/platform-postgres", helmfileCoreEnv...)
	image, _ := dig(renderedObject(t, out, "Cluster", "platform-postgres"), "spec", "imageName").(string)
	if strings.Contains(image, "-minimal-") {
		t.Errorf("the cluster runs %q: the minimal image ships none of the extensions a database may declare", image)
	}
}

// The three data-plane services are published by other repositories, under these names, at
// a develop build (develop-<sha7>) or a release (X.Y.Z).
func TestStaging_PinsTheDataPlaneImagesByTheNameTheyArePublishedWith(t *testing.T) {
	for service, repository := range map[string]string{
		"loopmem": "ghcr.io/getloopscale/loopmem", "looprag": "ghcr.io/getloopscale/looprag", "looptrace": "ghcr.io/getloopscale/looptrace",
	} {
		release := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", service,
			"infra/helm/data-plane-service", stagingOutputs...)
		deployment := renderedObject(t, release, "Deployment", service)
		if deployment == nil {
			t.Errorf("the %s release renders no Deployment", service)
			continue
		}
		containers, _ := dig(deployment, "spec", "template", "spec", "containers").([]any)
		image, _ := dig(containers[0].(map[string]any), "image").(string)
		if !regexp.MustCompile("^" + regexp.QuoteMeta(repository) + `:(develop-[0-9a-f]{7}|[0-9]+\.[0-9]+\.[0-9]+)$`).MatchString(image) {
			t.Errorf("%s runs %q, want %s at a develop build or a release", service, image, repository)
		}
	}
}

// Staging exercises the autoscaler the data services would run with elsewhere. The
// ceiling is two replicas: the host has about 3 GiB to spare (measured 2026-11-30), and
// each replica may take up to its 1Gi memory limit.
func TestStaging_AutoscalesTheDataPlaneServices(t *testing.T) {
	for _, service := range []string{"looptrace", "loopmem", "looprag"} {
		release := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", service,
			"infra/helm/data-plane-service", stagingOutputs...)
		hpa := renderedObject(t, release, "HorizontalPodAutoscaler", service)
		if hpa == nil {
			t.Errorf("the %s release renders no HorizontalPodAutoscaler", service)
			continue
		}
		if got := dig(hpa, "spec", "minReplicas"); got != 1 {
			t.Errorf("%s: minReplicas = %v, want 1", service, got)
		}
		if got := dig(hpa, "spec", "maxReplicas"); got != 2 {
			t.Errorf("%s: maxReplicas = %v, want 2", service, got)
		}
	}
}
