// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"fmt"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

func baseInput() RenderInput {
	return RenderInput{
		Plan:                "starter",
		AppRequestBodyLimit: 32 << 20,
		TenantID:            "acme",
		ProjectID:           "webapp",
		Environment:         "production",
		BuildID:             "build-001",
		ReleaseID:           "rel-001",
		BaseDomain:          "getloopscale.app.com",
		ClusterIssuerName:   "test-issuer", // B14: RenderDocs refuses an empty issuer
	}
}

func TestRender_ServerApp_ProducesFiveDocuments(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	result, _ := Render(input)
	docs := strings.Split(result, "\n---\n")

	// Deployment + PDB + Service + Certificate + body-limit and retry Middlewares + IngressRoute = 7
	if len(docs) != 7 {
		t.Fatalf("expected 7 YAML documents (Deployment, PDB, Service, Certificate, two Middlewares, IngressRoute), got %d", len(docs))
	}
}

func TestRender_WorkerApp_ProducesTwoDocuments(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "processor", Type: "worker", ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	result, _ := Render(input)
	docs := strings.Split(result, "\n---\n")

	// Deployment + PDB = 2 (F1-C2: workers MUST get PDB)
	if len(docs) != 2 {
		t.Fatalf("expected 2 YAML documents (Deployment, PDB), got %d", len(docs))
	}
}

func TestRender_MOD1_SpecialCharsInEnvValues_ProducesValidYAML(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{
			Name:     "api",
			Type:     "server",
			Port:     3000,
			ImageRef: "reg:5000/acme/webapp:abc123",
			Env: map[string]string{
				"DB_URL":      "postgres://user:p@ss#word@host:5432/db",
				"COMMENT":     "value with # hash and : colon",
				"JSON_CONFIG": `{"key": "value", "nested": {"a": 1}}`,
				"MULTILINE":   "line1\nline2\nline3",
				"CURLY":       "{braces} and [brackets]",
			},
		},
	}

	result, _ := Render(input)

	// Every document must be valid YAML
	docs := strings.Split(result, "\n---\n")
	for i, doc := range docs {
		var parsed interface{}
		if err := sigsyaml.Unmarshal([]byte(doc), &parsed); err != nil {
			t.Errorf("document %d is not valid YAML: %v\ndocument:\n%s", i, err, doc)
		}
	}
}

// MOD-5: Rendering must be deterministic — same input, same output.
func TestRender_MOD5_DeterministicOutput(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{
			Name:     "api",
			Type:     "server",
			Port:     8080,
			ImageRef: "reg:5000/acme/webapp:abc123",
			Env: map[string]string{
				"Z_VAR": "last",
				"A_VAR": "first",
				"M_VAR": "middle",
			},
		},
	}

	// Render 50 times and verify all outputs are identical.
	first, _ := Render(input)
	for i := 0; i < 50; i++ {
		got, _ := Render(input)
		if got != first {
			t.Fatalf("non-deterministic output detected on iteration %d", i)
		}
	}
}

// IngressRoute must use tls.secretName referencing the cert-manager Certificate, not certResolver.
func TestRender_IngressRouteTLS_UsesSecretName(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	result, _ := Render(input)

	if strings.Contains(result, "certResolver") {
		t.Error("IngressRoute must not contain certResolver — should use tls.secretName")
	}

	// Verify tls.secretName references the project-scoped Certificate secret
	// (Achado #17: tls-<project>-<app> avoids collision with same-named apps
	// in other projects sharing the tenant env namespace).
	if !strings.Contains(result, "secretName: tls-webapp-api") {
		t.Error("IngressRoute must contain 'secretName: tls-webapp-api' referencing the project-scoped Certificate secret")
	}

	// Verify a Certificate CR is generated
	if !strings.Contains(result, "kind: Certificate") {
		t.Error("output must contain a cert-manager Certificate CR")
	}
	// B14: Certificate must use the ClusterIssuer from input, not a hardcoded default.
	if !strings.Contains(result, "name: test-issuer") {
		t.Errorf("Certificate must reference input.ClusterIssuerName (test-issuer):\n%s", result)
	}
}

// B14 (MEET-2026-04-23-058): empty ClusterIssuerName is a programmer error.
// Plan v1.2 T3.1 — Render now returns (string, error) instead of panicking.
// The contract is unchanged at the boundary (caller MUST surface this); the
// failure mode is just recoverable now.
func TestRender_ReturnsErrorOnEmptyClusterIssuerName(t *testing.T) {
	input := RenderInput{
		Plan:        "starter",
		TenantID:    "acme",
		ProjectID:   "webapp",
		Environment: "production",
		BuildID:     "build-001",
		ReleaseID:   "rel-001",
		BaseDomain:  "getloopscale.app.com",
		// ClusterIssuerName intentionally empty
		Apps: []AppManifestInput{
			{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/a/b:c"},
		},
	}
	out, err := Render(input)
	if err == nil {
		t.Fatal("Render must return error when ClusterIssuerName is empty; got nil")
	}
	if out != "" {
		t.Errorf("Render must return empty string on error, got %q", out)
	}
	if !strings.Contains(err.Error(), "ClusterIssuerName") {
		t.Errorf("error message must mention ClusterIssuerName, got: %v", err)
	}
}

func TestRender_WorkerApp_HasNoPortsOrProbes(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "worker", Type: "worker", ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	result, _ := Render(input)

	if strings.Contains(result, "containerPort") {
		t.Error("worker app should not have container ports")
	}
	if strings.Contains(result, "startupProbe") {
		t.Error("worker app should not have startup probe")
	}
	if strings.Contains(result, "readinessProbe") {
		t.Error("worker app should not have readiness probe")
	}
	if strings.Contains(result, "livenessProbe") {
		t.Error("worker app should not have liveness probe")
	}
}

func TestRender_ServerApp_DefaultPort3000(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 0, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	result, _ := Render(input)

	if !strings.Contains(result, "containerPort: 3000") {
		t.Error("server app with port=0 should default to 3000")
	}
}

func TestRender_SecretsGenerateEnvFrom(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{
			Name:     "api",
			Type:     "server",
			Port:     8080,
			ImageRef: "reg:5000/acme/webapp:abc123",
			Secrets:  []string{"db-credentials"},
		},
	}

	result, _ := Render(input)

	expectedSecretRef := "user-secrets-acme-webapp-production-api"
	if !strings.Contains(result, expectedSecretRef) {
		t.Errorf("expected envFrom secretRef name %q in output", expectedSecretRef)
	}
}

func TestRender_Namespace(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	result, _ := Render(input)

	// Canonical refactor 2026-06-07: namespace = loop-runtime-<tenant>-<project>-<env>.
	if !strings.Contains(result, "namespace: loop-runtime-acme-webapp-production") {
		t.Errorf("namespace should be loop-runtime-{tenant}-{project}-{env}; rendered:\n%s", result)
	}
}

func TestRender_Hostname(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	result, _ := Render(input)

	expectedHost := "acme-webapp-api-production.getloopscale.app.com"
	if !strings.Contains(result, expectedHost) {
		t.Errorf("expected hostname %q in IngressRoute", expectedHost)
	}
}

func TestRender_MultipleApps(t *testing.T) {
	input := baseInput()
	// Fixed LoopZeroKit stack: service shapes are server|worker only (the `frontend`
	// type was pruned from the contract — simplify-deploy-loopzerokit-only D5/F-tests-2).
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
		{Name: "worker", Type: "worker", ImageRef: "reg:5000/acme/webapp:abc123"},
		{Name: "web", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	result, _ := Render(input)
	docs := strings.Split(result, "\n---\n")

	// server=7 + worker=2 + server=7 = 16
	if len(docs) != 16 {
		t.Fatalf("expected 16 YAML documents, got %d", len(docs))
	}

	// All documents must be valid YAML
	for i, doc := range docs {
		var parsed interface{}
		if err := sigsyaml.Unmarshal([]byte(doc), &parsed); err != nil {
			t.Errorf("document %d is not valid YAML: %v", i, err)
		}
	}
}

func TestRender_EnvVarsSortedByKey(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{
			Name:     "api",
			Type:     "worker",
			ImageRef: "reg:5000/acme/webapp:abc123",
			Env: map[string]string{
				"ZEBRA":  "z",
				"ALPHA":  "a",
				"MIDDLE": "m",
			},
		},
	}

	result, _ := Render(input)

	alphaIdx := strings.Index(result, "ALPHA")
	middleIdx := strings.Index(result, "MIDDLE")
	zebraIdx := strings.Index(result, "ZEBRA")

	if alphaIdx == -1 || middleIdx == -1 || zebraIdx == -1 {
		t.Fatal("expected all env vars to be present in output")
	}
	if alphaIdx >= middleIdx || middleIdx >= zebraIdx {
		t.Error("env vars should be sorted alphabetically by key")
	}
}

func TestRender_AllDocumentsAreValidYAML(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{
			Name:     "api",
			Type:     "server",
			Port:     8080,
			ImageRef: "reg:5000/acme/webapp:abc123",
			Secrets:  []string{"db-creds"},
			Env: map[string]string{
				"DATABASE_URL": "postgres://user:pass@db:5432/mydb",
			},
		},
	}

	result, _ := Render(input)
	docs := strings.Split(result, "\n---\n")

	for i, doc := range docs {
		var parsed map[string]interface{}
		if err := sigsyaml.Unmarshal([]byte(doc), &parsed); err != nil {
			t.Errorf("document %d is not valid YAML: %v\n---\n%s", i, err, doc)
			continue
		}

		// Every document must have apiVersion, kind, metadata
		if _, ok := parsed["apiVersion"]; !ok {
			t.Errorf("document %d missing apiVersion", i)
		}
		if _, ok := parsed["kind"]; !ok {
			t.Errorf("document %d missing kind", i)
		}
		if _, ok := parsed["metadata"]; !ok {
			t.Errorf("document %d missing metadata", i)
		}
	}
}

// --- Structural tests (F1-C7: parse YAML into typed structs, not string matching) ---

// parseDeployment extracts the first Deployment from rendered output.
func parseDeployment(t *testing.T, rendered string) k8sDeployment {
	t.Helper()
	docs := strings.Split(rendered, "\n---\n")
	for _, doc := range docs {
		var resource struct {
			Kind string `json:"kind"`
		}
		if err := sigsyaml.Unmarshal([]byte(doc), &resource); err != nil {
			continue
		}
		if resource.Kind == "Deployment" {
			var dep k8sDeployment
			if err := sigsyaml.Unmarshal([]byte(doc), &dep); err != nil {
				t.Fatalf("failed to parse Deployment: %v", err)
			}
			return dep
		}
	}
	t.Fatal("no Deployment found in rendered output")
	return k8sDeployment{}
}

// parsePDB extracts the first PDB from rendered output.
func parsePDB(t *testing.T, rendered string) k8sPDB {
	t.Helper()
	docs := strings.Split(rendered, "\n---\n")
	for _, doc := range docs {
		var resource struct {
			Kind string `json:"kind"`
		}
		if err := sigsyaml.Unmarshal([]byte(doc), &resource); err != nil {
			continue
		}
		if resource.Kind == "PodDisruptionBudget" {
			var pdb k8sPDB
			if err := sigsyaml.Unmarshal([]byte(doc), &pdb); err != nil {
				t.Fatalf("failed to parse PDB: %v", err)
			}
			return pdb
		}
	}
	t.Fatal("no PodDisruptionBudget found in rendered output")
	return k8sPDB{}
}

func TestRender_ServerApp_StartupProbe(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	dep := parseDeployment(t, mustRender(t, input))
	container := dep.Spec.Template.Spec.Containers[0]

	if container.StartupProbe == nil {
		t.Fatal("server app must have startup probe")
	}
	sp := container.StartupProbe
	if sp.HTTPGet.Path != "/health" {
		t.Errorf("startup probe path: got %q, want /health", sp.HTTPGet.Path)
	}
	if sp.PeriodSeconds != 5 {
		t.Errorf("startup probe periodSeconds: got %d, want 5", sp.PeriodSeconds)
	}
	if sp.TimeoutSeconds != 3 {
		t.Errorf("startup probe timeoutSeconds: got %d, want 3", sp.TimeoutSeconds)
	}
	if sp.FailureThreshold != 30 {
		t.Errorf("startup probe failureThreshold: got %d, want 30 (150s max startup)", sp.FailureThreshold)
	}
}

func TestRender_ServerApp_ReadinessProbeThresholds(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	dep := parseDeployment(t, mustRender(t, input))
	container := dep.Spec.Template.Spec.Containers[0]

	if container.ReadinessProbe == nil {
		t.Fatal("server app must have readiness probe")
	}
	rp := container.ReadinessProbe
	if rp.PeriodSeconds != 10 {
		t.Errorf("readiness periodSeconds: got %d, want 10", rp.PeriodSeconds)
	}
	if rp.TimeoutSeconds != 3 {
		t.Errorf("readiness timeoutSeconds: got %d, want 3", rp.TimeoutSeconds)
	}
	if rp.SuccessThreshold != 1 {
		t.Errorf("readiness successThreshold: got %d, want 1", rp.SuccessThreshold)
	}
	if rp.FailureThreshold != 3 {
		t.Errorf("readiness failureThreshold: got %d, want 3", rp.FailureThreshold)
	}
}

func TestRender_ServerApp_LivenessProbeThresholds(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	dep := parseDeployment(t, mustRender(t, input))
	container := dep.Spec.Template.Spec.Containers[0]

	if container.LivenessProbe == nil {
		t.Fatal("server app must have liveness probe")
	}
	lp := container.LivenessProbe
	if lp.PeriodSeconds != 15 {
		t.Errorf("liveness periodSeconds: got %d, want 15", lp.PeriodSeconds)
	}
	if lp.TimeoutSeconds != 3 {
		t.Errorf("liveness timeoutSeconds: got %d, want 3", lp.TimeoutSeconds)
	}
	if lp.SuccessThreshold != 1 {
		t.Errorf("liveness successThreshold: got %d, want 1", lp.SuccessThreshold)
	}
	if lp.FailureThreshold != 5 {
		t.Errorf("liveness failureThreshold: got %d, want 5 (more tolerant than readiness)", lp.FailureThreshold)
	}
}

func TestRender_Deployment_ProgressDeadlineAndMinReady(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	dep := parseDeployment(t, mustRender(t, input))

	// F1-C1: progressDeadlineSeconds = 210 (not 180)
	if dep.Spec.ProgressDeadlineSeconds != 210 {
		t.Errorf("progressDeadlineSeconds: got %d, want 210", dep.Spec.ProgressDeadlineSeconds)
	}
	if dep.Spec.MinReadySeconds != 10 {
		t.Errorf("minReadySeconds: got %d, want 10", dep.Spec.MinReadySeconds)
	}
}

func TestRender_Deployment_ZeroDowntimeRollingStrategy(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	dep := parseDeployment(t, mustRender(t, input))

	if dep.Spec.Strategy == nil {
		t.Fatal("deployment must have strategy defined")
	}
	if dep.Spec.Strategy.Type != "RollingUpdate" {
		t.Errorf("strategy type: got %q, want RollingUpdate", dep.Spec.Strategy.Type)
	}
	if dep.Spec.Strategy.RollingUpdate == nil {
		t.Fatal("strategy must have rollingUpdate config")
	}
	if dep.Spec.Strategy.RollingUpdate.MaxUnavailable != 0 {
		t.Errorf("maxUnavailable: got %d, want 0 (zero-downtime)", dep.Spec.Strategy.RollingUpdate.MaxUnavailable)
	}
	if dep.Spec.Strategy.RollingUpdate.MaxSurge != 1 {
		t.Errorf("maxSurge: got %d, want 1", dep.Spec.Strategy.RollingUpdate.MaxSurge)
	}
}

func TestRender_Deployment_GracefulShutdown(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	dep := parseDeployment(t, mustRender(t, input))

	if dep.Spec.Template.Spec.TerminationGracePeriodSeconds != 30 {
		t.Errorf("terminationGracePeriodSeconds: got %d, want 30", dep.Spec.Template.Spec.TerminationGracePeriodSeconds)
	}
}

func TestRender_ServerApp_PDB(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	pdb := parsePDB(t, mustRender(t, input))

	if pdb.APIVersion != "policy/v1" {
		t.Errorf("PDB apiVersion: got %q, want policy/v1", pdb.APIVersion)
	}
	// Achado #17: PDB name is project-scoped.
	if pdb.Metadata.Name != "webapp-api-pdb" {
		t.Errorf("PDB name: got %q, want webapp-api-pdb", pdb.Metadata.Name)
	}
	if pdb.Spec.MaxUnavailable != 1 {
		t.Errorf("PDB maxUnavailable: got %d, want 1", pdb.Spec.MaxUnavailable)
	}
	if pdb.Spec.UnhealthyPodEvictionPolicy != "AlwaysAllow" {
		t.Errorf("PDB unhealthyPodEvictionPolicy: got %q, want AlwaysAllow", pdb.Spec.UnhealthyPodEvictionPolicy)
	}
}

// F1-C2: Workers MUST get PDB (no tenant workload should block node drain)
func TestRender_WorkerApp_HasPDB(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "processor", Type: "worker", ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	pdb := parsePDB(t, mustRender(t, input))

	if pdb.Spec.UnhealthyPodEvictionPolicy != "AlwaysAllow" {
		t.Errorf("worker PDB unhealthyPodEvictionPolicy: got %q, want AlwaysAllow", pdb.Spec.UnhealthyPodEvictionPolicy)
	}
}

// Worker deployments also get strategy, deadline, and graceful shutdown
func TestRender_WorkerApp_DeploymentProtection(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "processor", Type: "worker", ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	dep := parseDeployment(t, mustRender(t, input))

	if dep.Spec.ProgressDeadlineSeconds != 210 {
		t.Errorf("worker progressDeadlineSeconds: got %d, want 210", dep.Spec.ProgressDeadlineSeconds)
	}
	if dep.Spec.Strategy == nil || dep.Spec.Strategy.RollingUpdate == nil {
		t.Fatal("worker must have rolling update strategy")
	}
	if dep.Spec.Strategy.RollingUpdate.MaxUnavailable != 0 {
		t.Errorf("worker maxUnavailable: got %d, want 0", dep.Spec.Strategy.RollingUpdate.MaxUnavailable)
	}
	if dep.Spec.Template.Spec.TerminationGracePeriodSeconds != 30 {
		t.Errorf("worker terminationGracePeriodSeconds: got %d, want 30", dep.Spec.Template.Spec.TerminationGracePeriodSeconds)
	}
}

// --- Sprint 7: Workload Security ---

// Task 7.1: Pod SecurityContext — pods must run as non-root with restricted capabilities.
func TestRender_SecurityContext_PodRunsAsNonRoot(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	dep := parseDeployment(t, mustRender(t, input))
	podSec := dep.Spec.Template.Spec.SecurityContext
	if podSec == nil {
		t.Fatal("pod must have securityContext")
		return
	}
	if podSec.RunAsNonRoot == nil || !*podSec.RunAsNonRoot {
		t.Error("pod securityContext.runAsNonRoot must be true")
	}
	if podSec.RunAsUser == nil || *podSec.RunAsUser != 1000 {
		t.Error("pod securityContext.runAsUser must be 1000")
	}
	if podSec.RunAsGroup == nil || *podSec.RunAsGroup != 1000 {
		t.Error("pod securityContext.runAsGroup must be 1000")
	}
	if podSec.FSGroup == nil || *podSec.FSGroup != 1000 {
		t.Error("pod securityContext.fsGroup must be 1000")
	}
}

func TestRender_SecurityContext_ContainerRestricted(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	dep := parseDeployment(t, mustRender(t, input))
	cSec := dep.Spec.Template.Spec.Containers[0].SecurityContext
	if cSec == nil {
		t.Fatal("container must have securityContext")
		return
	}
	if cSec.AllowPrivilegeEscalation == nil || *cSec.AllowPrivilegeEscalation {
		t.Error("container securityContext.allowPrivilegeEscalation must be false")
	}
	if cSec.ReadOnlyRootFilesystem == nil || !*cSec.ReadOnlyRootFilesystem {
		t.Error("container securityContext.readOnlyRootFilesystem must be true")
	}
	if cSec.Capabilities == nil || len(cSec.Capabilities.Drop) == 0 || cSec.Capabilities.Drop[0] != "ALL" {
		t.Error("container securityContext.capabilities.drop must contain ALL")
	}
}

func TestRender_SecurityContext_WorkerAlsoSecured(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "worker", Type: "worker", ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	dep := parseDeployment(t, mustRender(t, input))
	if dep.Spec.Template.Spec.SecurityContext == nil {
		t.Fatal("worker pod must also have securityContext")
	}
	if dep.Spec.Template.Spec.Containers[0].SecurityContext == nil {
		t.Fatal("worker container must also have securityContext")
	}
}

// Task 7.4: ServiceAccount — pods must use a dedicated SA, not default.
func TestRender_ServiceAccount_Dedicated(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	dep := parseDeployment(t, mustRender(t, input))
	if dep.Spec.Template.Spec.ServiceAccountName != "loop-runtime-app" {
		t.Errorf("serviceAccountName: got %q, want loop-runtime-app", dep.Spec.Template.Spec.ServiceAccountName)
	}
	if dep.Spec.Template.Spec.AutomountServiceAccountToken == nil || *dep.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Error("automountServiceAccountToken must be false")
	}
}

// Backward compatibility: baseInput with no new config produces valid manifests (W3 gate)
func TestRender_BackwardCompat_DefaultsApplied(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	result, _ := Render(input)
	docs := strings.Split(result, "\n---\n")

	// Must produce exactly 7 documents (Deployment + PDB + Service + Certificate + two Middlewares + IngressRoute)
	if len(docs) != 7 {
		t.Fatalf("backward compat: expected 7 docs, got %d", len(docs))
	}

	// All documents must be valid YAML
	for i, doc := range docs {
		var parsed interface{}
		if err := sigsyaml.Unmarshal([]byte(doc), &parsed); err != nil {
			t.Errorf("backward compat: document %d is not valid YAML: %v", i, err)
		}
	}

	// Deployment must have all protection fields with defaults
	dep := parseDeployment(t, result)
	if dep.Spec.ProgressDeadlineSeconds == 0 {
		t.Error("backward compat: progressDeadlineSeconds must have a default value")
	}
	if dep.Spec.Strategy == nil {
		t.Error("backward compat: strategy must have a default value")
	}
}

// --- Custom Domains (MEET-2026-04-05-033) ---

func TestRender_CustomDomain_AddsExtraIngressAndCert(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{
			Name:     "api",
			Type:     "server",
			Port:     8080,
			ImageRef: "reg:5000/acme/webapp:abc123",
			CustomDomains: []CustomDomainInput{
				{Domain: "api.mycompany.com", ID: "dom-12345678"},
			},
		},
	}

	result, _ := Render(input)
	docs := strings.Split(result, "\n---\n")

	// Base: Deployment + PDB + Service + Certificate + two Middlewares + IngressRoute = 7
	// Custom domain: +1 Certificate + 1 IngressRoute = 2 (it shares the app's Middlewares)
	// Total: 9
	if len(docs) != 9 {
		t.Fatalf("expected 9 YAML documents (7 base + 2 custom domain), got %d", len(docs))
	}

	// Verify custom domain Certificate
	found := false
	for _, doc := range docs {
		if strings.Contains(doc, "api.mycompany.com") && strings.Contains(doc, "Certificate") {
			found = true
			var cert certManagerCertificate
			if err := sigsyaml.Unmarshal([]byte(doc), &cert); err != nil {
				t.Fatalf("failed to parse custom domain cert: %v", err)
			}
			if cert.Spec.DNSNames[0] != "api.mycompany.com" {
				t.Errorf("expected dnsNames[0] = api.mycompany.com, got %s", cert.Spec.DNSNames[0])
			}
			if cert.Metadata.Name != "tls-cd-api-mycompany-com" {
				t.Errorf("expected cert name tls-cd-api-mycompany-com, got %s", cert.Metadata.Name)
			}
		}
	}
	if !found {
		t.Error("custom domain Certificate not found in rendered manifests")
	}
}

// Where the edge terminates TLS for custom domains, the customer's name never resolves to
// the cell, so a certificate the cell asked for could never be issued by a real ACME
// issuer. The domain's route serves HTTPS with the certificate the cell already has, and
// depends on nothing it would wait for (#991).
func TestRender_CustomDomainServedThroughTheEdgeNeedsNoCertificateOnTheCell(t *testing.T) {
	input := baseInput()
	input.CustomDomainTLSAtEdge = true
	input.Apps = []AppManifestInput{
		{
			Name:     "api",
			Type:     "server",
			Port:     8080,
			ImageRef: "reg:5000/acme/webapp:abc123",
			CustomDomains: []CustomDomainInput{
				{Domain: "api.mycompany.com", ID: "dom-12345678"},
			},
		},
	}

	result, err := Render(input)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	var route *traefikIngressRoute
	for _, doc := range strings.Split(result, "\n---\n") {
		var head struct {
			Kind     string      `json:"kind"`
			Metadata k8sMetadata `json:"metadata"`
		}
		if err := sigsyaml.Unmarshal([]byte(doc), &head); err != nil {
			t.Fatalf("a rendered document is not YAML: %v", err)
		}
		if head.Metadata.Name == "tls-cd-api-mycompany-com" || (head.Kind == "Certificate" && strings.Contains(doc, "api.mycompany.com")) {
			t.Errorf("the cell asks for a certificate for the custom domain:\n%s", doc)
		}
		if head.Kind == "IngressRoute" && head.Metadata.Name == "cd-api-mycompany-com" {
			route = &traefikIngressRoute{}
			if err := sigsyaml.Unmarshal([]byte(doc), route); err != nil {
				t.Fatalf("parse the custom domain IngressRoute: %v", err)
			}
		}
	}
	if route == nil {
		t.Fatalf("no IngressRoute for the custom domain:\n%s", result)
	}
	if route.Spec.TLS == nil {
		t.Fatal("the custom domain's route has no tls section, so Traefik would not serve it on websecure, where the origin ALB sends HTTPS")
	}
	if route.Spec.TLS.SecretName != "" {
		t.Errorf("the custom domain's route waits for Secret %q, which nothing issues", route.Spec.TLS.SecretName)
	}
}

func TestRender_CustomDomain_IngressRouteHostMatch(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{
			Name:     "web",
			Type:     "server",
			Port:     3000,
			ImageRef: "reg:5000/acme/webapp:abc123",
			CustomDomains: []CustomDomainInput{
				{Domain: "www.example.io", ID: "dom-aabbccdd"},
			},
		},
	}

	result, _ := Render(input)

	if !strings.Contains(result, "Host(`www.example.io`)") {
		t.Error("custom domain IngressRoute missing Host() match for www.example.io")
	}
}

func TestRender_CustomDomain_NamingIsDomainDerived(t *testing.T) {
	// MEET-033: resource names must be domain-derived, not index-based
	input := baseInput()
	input.Apps = []AppManifestInput{
		{
			Name:     "api",
			Type:     "server",
			Port:     8080,
			ImageRef: "reg:5000/acme/webapp:abc123",
			CustomDomains: []CustomDomainInput{
				{Domain: "api.mycompany.com", ID: "dom-1"},
				{Domain: "staging.mycompany.com", ID: "dom-2"},
			},
		},
	}

	result, _ := Render(input)

	// Domain-derived names should be stable regardless of order
	if !strings.Contains(result, "cd-api-mycompany-com") {
		t.Error("expected domain-derived name cd-api-mycompany-com")
	}
	if !strings.Contains(result, "cd-staging-mycompany-com") {
		t.Error("expected domain-derived name cd-staging-mycompany-com")
	}
	// Should NOT contain index-based names
	if strings.Contains(result, "custom-0") || strings.Contains(result, "custom-1") {
		t.Error("found index-based naming — must use domain-derived names (MEET-033)")
	}
}

func TestRender_CustomDomain_NoCustomDomains_NoExtraDocs(t *testing.T) {
	input := baseInput()
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
	}

	result, _ := Render(input)
	docs := strings.Split(result, "\n---\n")

	// No custom domains → 7 docs
	if len(docs) != 7 {
		t.Fatalf("expected 7 YAML documents without custom domains, got %d", len(docs))
	}
}

func TestDomainResourceNames_Short(t *testing.T) {
	cases := []struct {
		domain      string
		wantIngress string
		wantCert    string
	}{
		{"api.mycompany.com", "cd-api-mycompany-com", "tls-cd-api-mycompany-com"},
		{"www.example.io", "cd-www-example-io", "tls-cd-www-example-io"},
		{"A.B.C", "cd-a-b-c", "tls-cd-a-b-c"},
	}
	for _, tc := range cases {
		ingress, cert := domainResourceNames(tc.domain)
		if ingress != tc.wantIngress {
			t.Errorf("domainResourceNames(%q) ingress = %q, want %q", tc.domain, ingress, tc.wantIngress)
		}
		if cert != tc.wantCert {
			t.Errorf("domainResourceNames(%q) cert = %q, want %q", tc.domain, cert, tc.wantCert)
		}
	}
}

// A domain's IngressRoute is named per root by the cell (a 9-character suffix) and copied
// by a canary as <route>-canary, so its name has at most 63-9-7 = 47 characters. The
// Certificate, which the cell does not name per root, keeps its name (#1709).
func TestDomainResourceNames_FitsThePerRootLimit(t *testing.T) {
	d52 := strings.Repeat("a", 40) + ".example.com"
	d70 := strings.Repeat("b", 58) + ".example.com"
	cases := []struct {
		domain   string
		wantCert string
	}{
		{d52, "tls-cd-" + strings.Repeat("a", 40) + "-example-com"},
		{d70, "tls-" + ("cd-" + strings.Repeat("b", 58))[:50] + "-" + fmt.Sprintf("%x", hashDomain(d70))[:8]},
	}
	for _, tc := range cases {
		ingress, cert := domainResourceNames(tc.domain)
		if len(ingress) > 47 {
			t.Errorf("domainResourceNames(%q) ingress %q has %d characters, want at most 47", tc.domain, ingress, len(ingress))
		}
		if len(ingress+"-canary") > 54 {
			t.Errorf("the canary copy of %q has more than 54 characters", ingress)
		}
		if !strings.HasPrefix(ingress, "cd-") {
			t.Errorf("ingress %q must start with cd-", ingress)
		}
		if want := ("cd-" + strings.ReplaceAll(tc.domain, ".", "-"))[:38] + "-" + fmt.Sprintf("%x", hashDomain(tc.domain))[:8]; ingress != want {
			t.Errorf("domainResourceNames(%q) ingress = %q, want %q", tc.domain, ingress, want)
		}
		if cert != tc.wantCert {
			t.Errorf("domainResourceNames(%q) cert = %q, want the unchanged %q", tc.domain, cert, tc.wantCert)
		}
		if len(cert) > 63 {
			t.Errorf("cert %q has %d characters, want at most 63", cert, len(cert))
		}
	}

	// A domain whose route fits keeps its name: cd- plus 44 characters is 47.
	d44 := strings.Repeat("c", 32) + ".example.com"
	if ingress, cert := domainResourceNames(d44); ingress != "cd-"+strings.Repeat("c", 32)+"-example-com" || cert != "tls-"+ingress {
		t.Errorf("domainResourceNames(%q) = %q, %q, want the unhashed name", d44, ingress, cert)
	}
}

func TestDomainResourceNames_LongDomain_FitsIn63Chars(t *testing.T) {
	// CODE-005 fix: both names must be ≤ 63 characters
	longDomain := "very-long-subdomain-name.with-many-parts.that-exceeds-the-limit.mycompany.com"
	ingress, cert := domainResourceNames(longDomain)

	if len(ingress) > 63 {
		t.Errorf("ingress name %q is %d chars (max 63)", ingress, len(ingress))
	}
	if len(cert) > 63 {
		t.Errorf("cert name %q is %d chars (max 63)", cert, len(cert))
	}
	if !strings.HasPrefix(cert, "tls-") {
		t.Errorf("cert name %q must start with tls-", cert)
	}
}

func TestDomainResourceNames_CollisionSafety(t *testing.T) {
	// Two domains that share the same prefix but differ after char 50 must produce different names
	d1 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.example.com"
	d2 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.example.org"
	ingress1, _ := domainResourceNames(d1)
	ingress2, _ := domainResourceNames(d2)

	if ingress1 == ingress2 {
		t.Errorf("collision: %q and %q both produce %q", d1, d2, ingress1)
	}

	// Under the 47-character bound the hash takes over after 38 characters.
	d3 := strings.Repeat("a", 40) + ".example.com"
	d4 := strings.Repeat("a", 40) + ".example.org"
	ingress3, _ := domainResourceNames(d3)
	ingress4, _ := domainResourceNames(d4)
	if ingress3 == ingress4 {
		t.Errorf("collision: %q and %q both produce %q", d3, d4, ingress3)
	}
}
