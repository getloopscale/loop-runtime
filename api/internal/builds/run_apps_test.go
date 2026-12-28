// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

func TestCheckRunApps(t *testing.T) {
	web := deploycontracts.AppSpec{Name: "web", Type: deploycontracts.AppTypeServer, Port: 8080}
	run := deploycontracts.AppSpec{Name: "extract", Type: deploycontracts.AppTypeRun, TimeoutSeconds: 900}
	noTimeout := deploycontracts.AppSpec{Name: "extract", Type: deploycontracts.AppTypeRun}
	cases := []struct {
		name string
		apps []deploycontracts.AppSpec
		want string // a part of the refusal; empty when accepted
	}{
		{"server alone", []deploycontracts.AppSpec{web}, ""},
		{"a run beside a server", []deploycontracts.AppSpec{web, run}, ""},
		{"runs alone", []deploycontracts.AppSpec{run}, "loop-runtime#1767"},
		{"a run without a timeout", []deploycontracts.AppSpec{web, noTimeout}, "needs one from 1 to 86400"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := checkRunApps(c.apps)
			if c.want == "" {
				if err != nil {
					t.Errorf("refused: %v", err)
				}
				return
			}
			var lre *loopruntimeerrors.LoopRuntimeError
			if !errors.As(err, &lre) || lre.Code != "VALIDATION_FAILED" || !strings.Contains(lre.Message, c.want) {
				t.Errorf("error = %v, want VALIDATION_FAILED saying %q", err, c.want)
			}
		})
	}
}

// A run is served by no Service: the build ensures no LoopRuntimeApplication for it, which
// would give it a hostname and probe its reachability.
func TestEnsureApplicationCRsLeavesRunsOut(t *testing.T) {
	f := newReconcileLoopFakes()
	loop := f.buildLoop(BuildReconcileLoopConfig{})
	loop.ensureApplicationCRs(context.Background(), &db.Build{ID: "b1", TenantID: "tn", ProjectID: "agents", Environment: "production"},
		[]db.BuildAppSpec{{Name: "web", Type: "server", Port: 8080}, {Name: "extract", Type: "run", TimeoutSeconds: 900}})
	if len(f.appCRMgr.calls) != 1 || f.appCRMgr.calls[0].AppName != "web" {
		t.Errorf("ensured %+v, want web alone", f.appCRMgr.calls)
	}
}
