// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deploycontracts

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
)

// A run in a release starts nothing: the release's render has the server's objects and no
// object of the run, in the documents the GitOps path writes and in the snapshot the cell
// delivers (phase 6.1 of #1062, section 6.9 of the operator plan).
func TestRunDefinitionDoesNotExecuteOnDeployment(t *testing.T) {
	apps, err := BuildManifestApps(context.Background(), BuildManifestAppsInput{
		RegistryURL: "registry.example.com", TenantID: "tn-1", ProjectID: "agents", ProjectRef: "proj-0a1b2c3d", Environment: "production",
		CommitSHA: "abc123",
		Apps: []db.BuildAppSpec{
			{Name: "web", Type: AppTypeServer, Port: 8080},
			{Name: "extract", Type: AppTypeRun, Start: "python extract.py", TimeoutSeconds: 900},
		},
		AppDigests: map[string]string{"web": digestFor("web"), "extract": digestFor("extract")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 1 || apps[0].Name != "web" {
		t.Fatalf("manifest apps = %+v, want web alone", apps)
	}
	input := manifests.RenderInput{
		Plan: "starter", AppRequestBodyLimit: 32 << 20, TenantID: "tn-1", ProjectID: "agents",
		Environment: "production", BuildID: "build-1", ReleaseID: "rel-1", BaseDomain: "apps.example.com",
		ClusterIssuerName: "issuer", Apps: apps,
	}
	docs, err := manifests.RenderDocs(input)
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) == 0 {
		t.Fatal("the render has no documents; the server must still render")
	}
	for _, d := range docs {
		if strings.Contains(d.Name, "extract") || strings.Contains(d.YAML, "python extract.py") || strings.Contains(d.YAML, digestFor("extract")) {
			t.Errorf("%s %s renders the run", d.Kind, d.Name)
		}
	}
	snapshot, err := manifests.RenderSnapshot(input)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(snapshot), "extract") {
		t.Errorf("the snapshot names the run: %s", snapshot)
	}
}

// A render handed a run refuses it instead of rendering it as a server, the default of an
// unknown type: any path that builds its apps without BuildManifestApps is stopped.
func TestRenderRefusesARun(t *testing.T) {
	input := manifests.RenderInput{
		Plan: "starter", AppRequestBodyLimit: 32 << 20, TenantID: "tn-1", ProjectID: "agents",
		Environment: "production", BaseDomain: "apps.example.com", ClusterIssuerName: "issuer",
		Apps: []manifests.AppManifestInput{
			{Name: "web", Type: manifests.ServiceTypeServer, Port: 8080, ImageRef: "registry.example.com/web@sha256:" + digestFor("web")},
			{Name: "extract", Type: manifests.ServiceTypeRun, ImageRef: "registry.example.com/extract@sha256:" + digestFor("extract")},
		},
	}
	if _, err := manifests.RenderDocs(input); !errors.Is(err, manifests.ErrRunRendered) {
		t.Errorf("RenderDocs error = %v, want ErrRunRendered", err)
	}
	if _, err := manifests.RenderSnapshot(input); !errors.Is(err, manifests.ErrRunRendered) {
		t.Errorf("RenderSnapshot error = %v, want ErrRunRendered", err)
	}
}

// The type constants of the three packages name the same run.
func TestRunTypeIsTheRenderersRun(t *testing.T) {
	if AppTypeRun != manifests.ServiceTypeRun {
		t.Errorf("AppTypeRun %q, manifests.ServiceTypeRun %q", AppTypeRun, manifests.ServiceTypeRun)
	}
	if !(db.BuildAppSpec{Type: AppTypeRun}).IsRun() || (db.BuildAppSpec{Type: AppTypeWorker}).IsRun() {
		t.Error("db.BuildAppSpec.IsRun does not name the run type")
	}
}

// A run keeps its timeout and has no port, so its image exposes none.
func TestNormalizeAppKeepsTheTimeoutOfARun(t *testing.T) {
	unit, err := NormalizeApp("extract", AppSpec{Type: AppTypeRun, Runtime: "python", Start: "python extract.py", TimeoutSeconds: 900})
	if err != nil {
		t.Fatal(err)
	}
	if unit.Type != AppTypeRun || unit.Port != 0 || unit.TimeoutSeconds != 900 {
		t.Errorf("unit = %+v, want a run on no port with a timeout of 900", unit)
	}
}

func TestCheckRunShape(t *testing.T) {
	cases := []struct {
		name string
		app  AppSpec
		want string // a part of the error; empty when the app is accepted
	}{
		{"run with a timeout", AppSpec{Type: AppTypeRun, TimeoutSeconds: 1}, ""},
		{"run at the longest timeout", AppSpec{Type: AppTypeRun, TimeoutSeconds: MaxRunTimeoutSeconds}, ""},
		{"server without a timeout", AppSpec{Type: AppTypeServer, Port: 8080}, ""},
		{"run without a timeout", AppSpec{Type: AppTypeRun}, "needs one from 1 to 86400, got 0"},
		{"run past the longest timeout", AppSpec{Type: AppTypeRun, TimeoutSeconds: MaxRunTimeoutSeconds + 1}, "got 86401"},
		{"run with a port", AppSpec{Type: AppTypeRun, TimeoutSeconds: 60, Port: 8080}, "takes no port"},
		{"run with a healthcheck", AppSpec{Type: AppTypeRun, TimeoutSeconds: 60, HealthPath: "/health"}, "not probed"},
		{"run with replicas", AppSpec{Type: AppTypeRun, TimeoutSeconds: 60, Replicas: 2}, "remove replicas and autoscaling"},
		{"run with autoscaling", AppSpec{Type: AppTypeRun, TimeoutSeconds: 60, Autoscaling: &AppAutoscalingSpec{MaxReplicas: 2}}, "remove replicas and autoscaling"},
		{"server with a timeout", AppSpec{Type: AppTypeServer, TimeoutSeconds: 60}, "only a run takes a timeout"},
		{"worker with a timeout", AppSpec{Type: AppTypeWorker, TimeoutSeconds: 60}, "only a run takes a timeout"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := CheckRunShape("app", c.app)
			switch {
			case c.want == "" && err != nil:
				t.Errorf("refused: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("error = %v, want one that says %q", err, c.want)
			}
		})
	}
}

// A descriptor's run reaches the AppSpec with its type and timeout, and with no healthcheck.
func TestConvertDescriptorAppsCarriesARunsTimeout(t *testing.T) {
	got := convertDescriptor(t, `apps:
  extract:
    runtime: python
    start: python extract.py
    type: run
    timeout: 900
`)
	want := []AppSpec{{Name: "extract", Type: AppTypeRun, Runtime: "python", Path: ".", Start: "python extract.py", TimeoutSeconds: 900}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}
