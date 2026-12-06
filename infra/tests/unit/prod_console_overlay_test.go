// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// The console validates its production settings (Stripe, database, service auth) only when
// config.loopRuntimeEnv is "prod"; the chart default is "dev". Staging sets "prod", and the
// production overlay set nothing, so a production console would have skipped every check, and
// with billing.required false it would also have booted without the Stripe Secrets
// (getloopscale/loop-console#505).

package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"gopkg.in/yaml.v3"
)

// templateExpr matches a Helmfile template expression, replaced by an empty string so the
// overlay parses as plain YAML.
var templateExpr = regexp.MustCompile(`\{\{[^}]*\}\}`)

func TestTheProductionConsoleRunsWithTheProductionChecksAndCharges(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "infra/helmfile/values/prod/loop-console.yaml.gotmpl"))
	if err != nil {
		t.Fatal(err)
	}
	var overlay struct {
		Config struct {
			LoopRuntimeEnv string `yaml:"loopRuntimeEnv"`
		} `yaml:"config"`
		Billing struct {
			Required bool `yaml:"required"`
		} `yaml:"billing"`
	}
	if err := yaml.Unmarshal(templateExpr.ReplaceAll(raw, []byte(`""`)), &overlay); err != nil {
		t.Fatalf("values/prod/loop-console.yaml.gotmpl is not valid YAML once its templates are blanked: %v", err)
	}
	if overlay.Config.LoopRuntimeEnv != "prod" {
		t.Errorf("config.loopRuntimeEnv = %q; production must set \"prod\", or the console skips its production checks", overlay.Config.LoopRuntimeEnv)
	}
	if !overlay.Billing.Required {
		t.Error("billing.required is not true; the production console must refuse to start without its Stripe Secrets")
	}
}
