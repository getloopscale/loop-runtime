// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package qualitycli

import (
	"flag"
	"testing"
)

// The gate took an --allowlist of chart paths it would not scan. A security gate with an
// exemption list is a gate a single flag turns off (#1374), so it has none.
func TestClusterRoleNoSecretsStarTakesNoExemptions(t *testing.T) {
	fs := flag.NewFlagSet("cluster-role-no-secrets-star", flag.ContinueOnError)
	setupClusterRoleNoSecretsStar(fs)
	fs.VisitAll(func(f *flag.Flag) {
		t.Errorf("the gate registers flag --%s; it scans every chart and takes no exemptions", f.Name)
	})
}
