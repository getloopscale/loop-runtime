// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import "testing"

// The console refuses to boot when STRIPE_MODE does not match its Stripe key
// (getloopscale/loop-console#847): `test` refuses sk_live_ and rk_live_ keys, `live`
// refuses test keys. Staging runs the console in its production mode (loopRuntimeEnv
// "prod") with Stripe's test-mode keys, so an environment-based guard would not protect
// it; it declares STRIPE_MODE=test, and the console requires the setting in that mode.

func TestCloudChartLeavesStripeModeUnsetByDefault(t *testing.T) {
	rendered := renderChart(t, cloudChartDir(t), "loop-console", nil)
	config := renderedObject(t, rendered, "ConfigMap", "loop-console")
	if got, declared := dig(config, "data").(map[string]any)["STRIPE_MODE"]; declared {
		t.Errorf("STRIPE_MODE = %v, want it absent: the operator states the mode of the key it gives", got)
	}
}

func TestStagingConsoleRunsStripeInTestMode(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loop-console", "charts/loop-console", stagingOutputs...)
	config := renderedObject(t, rendered, "ConfigMap", "loop-console")
	if got := dig(config, "data", "STRIPE_MODE"); got != "test" {
		t.Errorf("STRIPE_MODE = %v, want test: staging holds Stripe's test-mode keys", got)
	}
}

func TestCloudChartRefusesAnUnknownStripeMode(t *testing.T) {
	if _, err := renderChartE(t, cloudChartDir(t), "loop-console", map[string]string{"config.stripeMode": "production"}); err == nil {
		t.Error("the chart rendered config.stripeMode=production; want the schema to admit only test and live")
	}
}

// Preprod runs the console in its production mode with Stripe's test-mode keys
// (aws.stripeSecret), as staging does. Without STRIPE_MODE the console refused to boot
// there and stayed in CrashLoopBackOff, so the preprod install timed out waiting for it
// on 2026-12-18.
func TestPreprodConsoleRunsStripeInTestMode(t *testing.T) {
	console := helmfileValues(t, "core.helmfile.yaml.gotmpl", "preprod", "loop-console", preprodOutputs...)
	if got := dig(console, "config", "loopRuntimeEnv"); got != "prod" {
		t.Fatalf("config.loopRuntimeEnv = %v, want prod: the test assumes the mode that requires STRIPE_MODE", got)
	}
	if got := dig(console, "config", "stripeMode"); got != "test" {
		t.Errorf("config.stripeMode = %v, want test: preprod holds Stripe's test-mode keys", got)
	}
}
