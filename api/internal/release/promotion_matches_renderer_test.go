// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"reflect"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"

	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

const promotionBaseDomain = "apps.example.test"

// promotionApps covers each kind of workload the renderer produces.
func promotionApps() []manifests.AppManifestInput {
	return []manifests.AppManifestInput{
		{Name: "web", Type: manifests.ServiceTypeServer, Port: 8080, ImageRef: "reg/web@sha256:aa"},
		{Name: "api", Type: manifests.ServiceTypeServer, Port: 3000, ImageRef: "reg/api@sha256:bb", Secrets: []string{"DB_URL"},
			Autoscaling: &manifests.AutoscalingConfig{MinReplicas: 1, MaxReplicas: 3, TargetCPU: 70, TargetMemory: 70}},
		{Name: "idle", Type: manifests.ServiceTypeServer, Port: 3000, ImageRef: "reg/idle@sha256:cc",
			Autoscaling: &manifests.AutoscalingConfig{MinReplicas: 0, MaxReplicas: 2}},
		{Name: "jobs", Type: manifests.ServiceTypeWorker, ImageRef: "reg/jobs@sha256:dd", Secrets: []string{"QUEUE_URL"}},
	}
}

func renderForPromotion(t *testing.T, env string, progressive bool) string {
	t.Helper()
	out, err := manifests.Render(manifests.RenderInput{
		TenantID: "t1", ProjectID: "p1", Environment: env, BuildID: "build-1", BaseDomain: promotionBaseDomain,
		ClusterIssuerName: "issuer", PrometheusAddress: "http://prometheus:9090", ProgressiveDelivery: progressive,
		Apps: promotionApps(),
	})
	if err != nil {
		t.Fatalf("render for %s: %v", env, err)
	}
	return out
}

func parseDocs(t *testing.T, manifestsYAML string) []map[string]any {
	t.Helper()
	var docs []map[string]any
	for _, raw := range strings.Split(manifestsYAML, "\n---\n") {
		var doc map[string]any
		if err := sigsyaml.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatalf("parse: %v\n%s", err, raw)
		}
		docs = append(docs, doc)
	}
	return docs
}

// A promoted release runs in the target environment what a deploy to that
// environment would run. Whatever the renderer derives from the environment has
// to follow the promotion, so the two are compared whole.
func TestPromotedManifestsAreTheOnesRenderedForTheTarget(t *testing.T) {
	for name, progressive := range map[string]bool{"progressive delivery": true, "plain deployment": false} {
		t.Run(name, func(t *testing.T) {
			// Arrange
			source := renderForPromotion(t, "staging", progressive)
			want := parseDocs(t, renderForPromotion(t, "production", progressive))

			// Act
			out, err := rewriteManifestsForEnv(source, "t1", "p1", "staging", "production", promotionBaseDomain)
			if err != nil {
				t.Fatalf("rewrite: %v", err)
			}

			// Assert
			got := parseDocs(t, out)
			if len(got) != len(want) {
				t.Fatalf("got %d documents, want %d", len(got), len(want))
			}
			for i := range want {
				if !reflect.DeepEqual(got[i], want[i]) {
					gotYAML, _ := sigsyaml.Marshal(got[i])
					wantYAML, _ := sigsyaml.Marshal(want[i])
					t.Errorf("%v differs from the one rendered for production\n--- promoted\n%s\n--- rendered\n%s", want[i]["kind"], gotYAML, wantYAML)
				}
			}
		})
	}
}

// Every structured place a pod can name a Secret in follows the promotion,
// and `optional` stays as it was. What only looks like a platform name, and any
// value of the customer's, stays.
func TestPromotionRenamesOnlyTheSecretsThePlatformNamed(t *testing.T) {
	// Arrange
	envWide := naming.UserSecretName("t1", "p1", "staging", "")
	appWide := naming.UserSecretName("t1", "p1", "staging", "web")
	source := `kind: Deployment
metadata: {name: p1-web, namespace: loop-runtime-t1-p1-staging}
spec:
  template:
    spec:
      imagePullSecrets: [{name: ` + envWide + `}, {name: registry-staging}]
      volumes:
      - {name: a, secret: {secretName: ` + appWide + `, optional: true}}
      - {name: b, projected: {sources: [{secret: {name: ` + envWide + `}}]}}
      initContainers:
      - name: migrate
        envFrom: [{secretRef: {name: ` + appWide + `}}]
      containers:
      - name: web
        args: [` + appWide + `]
        envFrom:
        - secretRef: {name: ` + envWide + `, optional: true}
        - secretRef: {name: ` + appWide + `}
        - secretRef: {name: ` + envWide + `-other}
        env:
        - {name: NOTE, value: ` + appWide + `}
        - {name: NAMESPACE, value: loop-runtime-t1-p1-staging}
        - {name: UPSTREAM, value: t1-p1-web-staging.` + promotionBaseDomain + `}
        - {name: KEY, valueFrom: {secretKeyRef: {name: ` + appWide + `, key: ` + appWide + `}}}
`
	want := `kind: Deployment
metadata: {name: p1-web, namespace: loop-runtime-t1-p1-production}
spec:
  template:
    spec:
      imagePullSecrets: [{name: user-secrets-t1-p1-production}, {name: registry-staging}]
      volumes:
      - {name: a, secret: {secretName: user-secrets-t1-p1-production-web, optional: true}}
      - {name: b, projected: {sources: [{secret: {name: user-secrets-t1-p1-production}}]}}
      initContainers:
      - name: migrate
        envFrom: [{secretRef: {name: user-secrets-t1-p1-production-web}}]
      containers:
      - name: web
        args: [` + appWide + `]
        envFrom:
        - secretRef: {name: user-secrets-t1-p1-production, optional: true}
        - secretRef: {name: user-secrets-t1-p1-production-web}
        - secretRef: {name: ` + envWide + `-other}
        env:
        - {name: NOTE, value: ` + appWide + `}
        - {name: NAMESPACE, value: loop-runtime-t1-p1-staging}
        - {name: UPSTREAM, value: t1-p1-web-staging.` + promotionBaseDomain + `}
        - {name: KEY, valueFrom: {secretKeyRef: {name: user-secrets-t1-p1-production-web, key: ` + appWide + `}}}
`

	// Act
	out, err := rewriteManifestsForEnv(source, "t1", "p1", "staging", "production", promotionBaseDomain)
	if err != nil {
		t.Fatalf("rewrite: %v", err)
	}

	// Assert
	if got := parseDocs(t, out)[0]; !reflect.DeepEqual(got, parseDocs(t, want)[0]) {
		t.Errorf("promoted manifest:\n%s\nwant:\n%s", out, want)
	}
}
