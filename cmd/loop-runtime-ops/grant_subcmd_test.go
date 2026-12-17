// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/pgparametergrant"
)

// grantCluster holds the privilege, or not, and the role, or not.
type grantCluster struct {
	roleExists, holds bool
	granted           []string
}

func (g *grantCluster) Primary(context.Context) (string, error) { return "tenant-postgres-1-1", nil }

func (g *grantCluster) SQL(_ context.Context, _, _, query string) (string, error) {
	switch {
	case strings.Contains(query, "pg_roles"):
		return map[bool]string{true: "t", false: "f"}[g.roleExists], nil
	case strings.Contains(query, "has_parameter_privilege"):
		return map[bool]string{true: "t", false: "f"}[g.holds], nil
	default:
		g.granted = append(g.granted, query)
		g.holds = true
		return "GRANT", nil
	}
}

// The platform operator reads the result from the Job's termination message: the report file
// holds {"result", "error"}, and the exit code says whether the role holds the privilege.
func TestGrantParameterWritesTheResultTheOperatorReads(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cluster *grantCluster
		result  string
		exit    int
	}{
		{"present", &grantCluster{roleExists: true, holds: true}, pgparametergrant.ResultPresent, 0},
		{"granted", &grantCluster{roleExists: true}, pgparametergrant.ResultGranted, 0},
		{"role missing", &grantCluster{}, pgparametergrant.ResultRoleMissing, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := filepath.Join(t.TempDir(), "report")
			exit := runGrantParameterOn(context.Background(), tc.cluster, []string{
				"--parameter", "loopscale.read_only_reason", "--role", "loopdatabases_provisioner", "--report-file", report,
			})
			if exit != tc.exit {
				t.Errorf("exit = %d, want %d", exit, tc.exit)
			}
			raw, err := os.ReadFile(report)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Result string `json:"result"`
				Error  string `json:"error"`
			}
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("report %q: %v", raw, err)
			}
			if got.Result != tc.result {
				t.Errorf("result = %q, want %q", got.Result, tc.result)
			}
			if (got.Error != "") != (tc.exit != 0) {
				t.Errorf("error = %q with exit %d", got.Error, tc.exit)
			}
		})
	}
}

func TestGrantParameterNeedsTheParameterAndTheRole(t *testing.T) {
	for _, args := range [][]string{
		{"--role", "loopdatabases_provisioner"},
		{"--parameter", "loopscale.read_only_reason"},
	} {
		c := &grantCluster{roleExists: true}
		if exit := runGrantParameterOn(context.Background(), c, args); exit != 1 {
			t.Errorf("%v: exit = %d, want 1", args, exit)
		}
		if len(c.granted) != 0 {
			t.Errorf("%v: granted %v", args, c.granted)
		}
	}
}
