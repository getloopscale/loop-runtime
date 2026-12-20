// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"
)

// The in-cluster postgresql release runs only where the environment says so
// (inClusterPostgres). Everywhere else Gitea, and Kratos and Hydra where their DSN is
// rendered (profile.localSecrets), name the environment's managed database at
// LOOP_RUNTIME_DB_HOST, as staging and preprod do, never a Service no release installs (#939).
func TestCoreDatabaseClientsNameTheEnvironmentsDatabase(t *testing.T) {
	managed := []string{"LOOP_RUNTIME_DB_HOST=db.example", "LOOP_RUNTIME_DB_PORT=25060"}
	for _, tc := range []struct {
		env, host, sslMode string
		dsn                bool // Kratos and Hydra get a DSN in their values (localSecrets)
	}{
		{"dev", "db.example:25060", "require", true},
		{"prod", "db.example:25060", "require", false},
		{"staging", "db.example:25060", "require", false},
		{"preprod", "db.example:25060", "require", false},
		{"standalone", "postgresql.loop-runtime-system.svc.cluster.local:5432", "disable", true},
	} {
		t.Run(tc.env, func(t *testing.T) {
			t.Parallel()
			outputs := append(append(append([]string{}, helmfileBuildEnv...), uniqueEnvOutputs(tc.env)...), managed...)
			gitea := helmfileValues(t, "core.helmfile.yaml.gotmpl", tc.env, "gitea", outputs...)
			if got := dig(gitea, "gitea", "config", "database", "HOST"); got != tc.host {
				t.Errorf("gitea database HOST = %v, want %s", got, tc.host)
			}
			if got := dig(gitea, "gitea", "config", "database", "SSL_MODE"); got != tc.sslMode {
				t.Errorf("gitea database SSL_MODE = %v, want %s", got, tc.sslMode)
			}
			for release, key := range map[string]string{"ory-kratos": "kratos", "ory-hydra": "hydra"} {
				values := helmfileValues(t, "core.helmfile.yaml.gotmpl", tc.env, release, outputs...)
				dsn, _ := dig(values, key, "config", "dsn").(string)
				if !tc.dsn {
					if dsn != "" {
						t.Errorf("%s renders a DSN outside localSecrets: %s", release, dsn)
					}
					continue
				}
				if want := "@" + tc.host + "/" + key + "?sslmode=" + tc.sslMode; !strings.Contains(dsn, want) {
					t.Errorf("%s dsn does not name %s", release, want)
				}
			}
		})
	}
}

// An environment with neither the in-cluster database nor LOOP_RUNTIME_DB_HOST stops at
// the render, naming the variable, instead of pointing Gitea at a Service that is not there.
func TestGiteaRenderRefusesWithoutTheManagedDatabaseHost(t *testing.T) {
	outputs := append(append([]string{}, helmfileBuildEnv...), uniqueEnvOutputs("prod")...)
	outputs = append(outputs, "LOOP_RUNTIME_DB_HOST=")
	_, stderr, err := helmfileRunResult(t, outputs, "-f", "infra/helmfile/core.helmfile.yaml.gotmpl", "-e", "prod",
		"--selector", "name=gitea", "--output-file-template", t.TempDir()+"/{{ .Release.Name }}.yaml", "write-values")
	if err == nil || !strings.Contains(stderr, "LOOP_RUNTIME_DB_HOST") {
		t.Fatalf("render without LOOP_RUNTIME_DB_HOST: err = %v, stderr does not name it:\n%s", err, truncate(stderr, 800))
	}
}
