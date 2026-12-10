// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"

	"github.com/getloopscale/loop-runtime/infra/tests/helm/chartrender"
)

// The dashboard image's Content-Security-Policy adds to 'self' the origins nginx reads
// from /etc/nginx/conf.d/csp-origins.conf (getloopscale/loop-console#525). The chart renders
// that file from config.cspConnectOrigins and config.cspFormOrigins and mounts it, and a
// change to it rolls the pods.
func TestLoopRuntimeDashboardMountsTheCSPOriginsOfItsEnvironment(t *testing.T) {
	chart := uniqueChart(t, "loop-console-dashboard")
	out := renderChart(t, chart, "loop-console-dashboard", map[string]string{
		"config.cspConnectOrigins": "{https://auth.example.com,https://cloud.example.com}",
		"config.cspFormOrigins":    "{https://auth.example.com}",
	})

	config := renderedObject(t, out, "ConfigMap", "loop-console-dashboard-config")
	origins, _ := dig(config, "data", "csp-origins.conf").(string)
	for _, want := range []string{
		`map "" $csp_connect_origins { default "https://auth.example.com https://cloud.example.com"; }`,
		`map "" $csp_form_origins { default "https://auth.example.com"; }`,
	} {
		if !strings.Contains(origins, want) {
			t.Errorf("csp-origins.conf lacks %q:\n%s", want, origins)
		}
	}

	docs := chartrender.SplitYAMLByKind(out, "Deployment")
	if len(docs) != 1 {
		t.Fatalf("loop-console-dashboard rendered %d Deployments, want 1", len(docs))
	}
	var deploy appsv1.Deployment
	if err := yaml.Unmarshal([]byte(docs[0]), &deploy); err != nil {
		t.Fatalf("decode the Deployment: %v", err)
	}
	mounted := false
	for _, m := range deploy.Spec.Template.Spec.Containers[0].VolumeMounts {
		if m.MountPath == "/etc/nginx/conf.d/csp-origins.conf" && m.SubPath == "csp-origins.conf" {
			mounted = true
		}
	}
	if !mounted {
		t.Errorf("csp-origins.conf is not mounted at /etc/nginx/conf.d/csp-origins.conf: %+v", deploy.Spec.Template.Spec.Containers[0].VolumeMounts)
	}
	if deploy.Spec.Template.Annotations["checksum/config"] == "" {
		t.Errorf("the pod template carries no checksum/config annotation: %v", deploy.Spec.Template.Annotations)
	}
}

// Without origins the file still defines both variables, empty, as the image's own does.
func TestLoopRuntimeDashboardCSPOriginsDefaultToSameOrigin(t *testing.T) {
	out := renderChart(t, uniqueChart(t, "loop-console-dashboard"), "loop-console-dashboard", nil)
	origins, _ := dig(renderedObject(t, out, "ConfigMap", "loop-console-dashboard-config"), "data", "csp-origins.conf").(string)
	for _, want := range []string{
		`map "" $csp_connect_origins { default ""; }`,
		`map "" $csp_form_origins { default ""; }`,
	} {
		if !strings.Contains(origins, want) {
			t.Errorf("csp-origins.conf lacks %q:\n%s", want, origins)
		}
	}
}

// Staging's dashboard reaches Kratos on the auth host, the control plane on the cloud host,
// and the bucket on the S3 edge host, where the Workspace page sends and reads files through
// URLs loopstore presigns. Without the S3 host the browser blocks the PUT before it leaves
// the page, and every upload fails.
func TestStagingDashboardAllowsItsAuthCloudAndStorageHosts(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "loop-console-dashboard", stagingOutputs...)
	connect := dig(values, "config", "cspConnectOrigins")
	form := dig(values, "config", "cspFormOrigins")
	wantConnect := []any{
		"https://auth.staging.getloopscale.com",
		"https://cloud.staging.getloopscale.com",
		"https://s3.staging.getloopscale.app",
	}
	// The cloud host serves Hydra's login and consent URLs. Browsers apply form-action to the
	// redirects after the login form, which end on the consent page there (#413).
	wantForm := []any{"https://auth.staging.getloopscale.com", "https://cloud.staging.getloopscale.com"}
	if !equalAny(connect, wantConnect) {
		t.Errorf("config.cspConnectOrigins = %v, want %v", connect, wantConnect)
	}
	if !equalAny(form, wantForm) {
		t.Errorf("config.cspFormOrigins = %v, want %v", form, wantForm)
	}
}

func equalAny(got any, want []any) bool {
	list, ok := got.([]any)
	if !ok || len(list) != len(want) {
		return false
	}
	for i := range want {
		if list[i] != want[i] {
			return false
		}
	}
	return true
}

// The artifact page frames the shared artifacts host (loop-runtime#286). The image's
// frame-src reads $csp_frame_origins from conf.d/csp-frame-origins.conf, a file apart from
// csp-origins.conf, which the chart renders from config.cspFrameOrigins and mounts.
func TestLoopRuntimeDashboardMountsTheCSPFrameOriginsOfItsEnvironment(t *testing.T) {
	out := renderChart(t, uniqueChart(t, "loop-console-dashboard"), "loop-console-dashboard", map[string]string{
		"config.cspFrameOrigins": "{https://artifacts.example.app}",
	})
	frames, _ := dig(renderedObject(t, out, "ConfigMap", "loop-console-dashboard-config"), "data", "csp-frame-origins.conf").(string)
	if want := `map "" $csp_frame_origins { default "https://artifacts.example.app"; }`; !strings.Contains(frames, want) {
		t.Errorf("csp-frame-origins.conf lacks %q:\n%s", want, frames)
	}
	docs := chartrender.SplitYAMLByKind(out, "Deployment")
	if len(docs) != 1 {
		t.Fatalf("loop-console-dashboard rendered %d Deployments, want 1", len(docs))
	}
	var deploy appsv1.Deployment
	if err := yaml.Unmarshal([]byte(docs[0]), &deploy); err != nil {
		t.Fatalf("decode the Deployment: %v", err)
	}
	mounted := false
	for _, m := range deploy.Spec.Template.Spec.Containers[0].VolumeMounts {
		if m.MountPath == "/etc/nginx/conf.d/csp-frame-origins.conf" && m.SubPath == "csp-frame-origins.conf" {
			mounted = true
		}
	}
	if !mounted {
		t.Errorf("csp-frame-origins.conf is not mounted at /etc/nginx/conf.d/csp-frame-origins.conf")
	}

	empty := renderChart(t, uniqueChart(t, "loop-console-dashboard"), "loop-console-dashboard", nil)
	frames, _ = dig(renderedObject(t, empty, "ConfigMap", "loop-console-dashboard-config"), "data", "csp-frame-origins.conf").(string)
	if want := `map "" $csp_frame_origins { default ""; }`; !strings.Contains(frames, want) {
		t.Errorf("without origins csp-frame-origins.conf lacks %q:\n%s", want, frames)
	}
}

// Staging's dashboard frames the artifacts host, and the API lets both hosts the console
// is served on frame an artifact.
func TestStagingDashboardFramesTheArtifactsHost(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "loop-console-dashboard", stagingOutputs...)
	if got, want := dig(values, "config", "cspFrameOrigins"), []any{"https://artifacts.staging.getloopscale.app"}; !equalAny(got, want) {
		t.Errorf("config.cspFrameOrigins = %v, want %v", got, want)
	}
}

// An artifact answers with frame-ancestors from LOOP_RUNTIME_ARTIFACTS_FRAME_ANCESTORS. On
// staging the console is served on the app host and on the cloud host, and the artifact
// page must open on both.
func TestStagingArtifactsMayBeFramedByBothConsoleHosts(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "loop-runtime-api", stagingOutputs...)
	got, _ := dig(values, "config", "loopRuntimeArtifactsFrameAncestors").(string)
	if want := "https://app.staging.getloopscale.com https://cloud.staging.getloopscale.com"; got != want {
		t.Errorf("config.loopRuntimeArtifactsFrameAncestors = %q, want %q", got, want)
	}
	api := renderChart(t, uniqueChart(t, "loop-runtime-api"), "loop-runtime-api", map[string]string{
		"config.loopRuntimeArtifactsFrameAncestors": "https://a.example.com",
	})
	if v, _ := configMapData(t, api, "loop-runtime-api")["LOOP_RUNTIME_ARTIFACTS_FRAME_ANCESTORS"].(string); v != "https://a.example.com" {
		t.Errorf("LOOP_RUNTIME_ARTIFACTS_FRAME_ANCESTORS = %q, want https://a.example.com", v)
	}
}
