// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package pgparametergrant

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeCluster answers psql the way PostgreSQL does for one role and one parameter: whether
// the role exists, and whether it holds SET on the parameter.
type fakeCluster struct {
	primary     string
	primaryErr  error
	roleExists  bool
	holds       bool
	grantErr    error
	grantSticks bool
	queries     []string
	pods        []string
}

func (f *fakeCluster) Primary(context.Context) (string, error) { return f.primary, f.primaryErr }

func (f *fakeCluster) SQL(_ context.Context, pod, database, query string) (string, error) {
	f.queries = append(f.queries, query)
	f.pods = append(f.pods, pod+"/"+database)
	switch {
	case strings.Contains(query, "pg_roles"):
		return boolOut(f.roleExists), nil
	case strings.Contains(query, "has_parameter_privilege"):
		return boolOut(f.holds), nil
	case strings.HasPrefix(query, "GRANT SET ON PARAMETER"):
		if f.grantErr != nil {
			return "", f.grantErr
		}
		f.holds = f.grantSticks
		return "GRANT", nil
	}
	return "", errors.New("unexpected query: " + query)
}

func boolOut(b bool) string {
	if b {
		return "t"
	}
	return "f"
}

func grants(f *fakeCluster) []string {
	var out []string
	for _, q := range f.queries {
		if strings.HasPrefix(q, "GRANT") {
			out = append(out, q)
		}
	}
	return out
}

func TestEnsureLeavesAGrantInPlaceAlone(t *testing.T) {
	f := &fakeCluster{primary: "tenant-postgres-1-1", roleExists: true, holds: true}

	result, err := Ensure(context.Background(), f, "loopscale.read_only_reason", "loopdatabases_provisioner")

	if err != nil || result != ResultPresent {
		t.Fatalf("Ensure = %q, %v; want %q", result, err, ResultPresent)
	}
	if g := grants(f); len(g) != 0 {
		t.Errorf("granted again what the role holds: %v", g)
	}
	for _, p := range f.pods {
		if p != "tenant-postgres-1-1/postgres" {
			t.Errorf("ran psql on %s, want the primary's postgres database", p)
		}
	}
}

// A REVOKE by hand is undone at the next check.
func TestEnsureGrantsAMissingPrivilegeAndChecksItHolds(t *testing.T) {
	f := &fakeCluster{primary: "tenant-postgres-1-2", roleExists: true, grantSticks: true}

	result, err := Ensure(context.Background(), f, "loopscale.read_only_reason", "loopdatabases_provisioner")

	if err != nil || result != ResultGranted {
		t.Fatalf("Ensure = %q, %v; want %q", result, err, ResultGranted)
	}
	want := []string{`GRANT SET ON PARAMETER loopscale.read_only_reason TO "loopdatabases_provisioner"`}
	if g := grants(f); strings.Join(g, "\n") != strings.Join(want, "\n") {
		t.Errorf("grants = %q, want %q", g, want)
	}
	if last := f.queries[len(f.queries)-1]; !strings.Contains(last, "has_parameter_privilege") {
		t.Errorf("the last query is %q: a GRANT is not trusted until the privilege reads back", last)
	}
}

func TestEnsureFailsWhenTheGrantDoesNotReadBack(t *testing.T) {
	f := &fakeCluster{primary: "p", roleExists: true, grantSticks: false}

	result, err := Ensure(context.Background(), f, "loopscale.read_only_reason", "loopdatabases_provisioner")

	if result != ResultFailed || err == nil {
		t.Errorf("Ensure = %q, %v; want %q and an error", result, err, ResultFailed)
	}
}

// CloudNativePG creates managed roles after the cluster is up: a missing role is reported
// apart from a failure, and nothing is granted to a role that is not there.
func TestEnsureReportsAMissingRoleWithoutGranting(t *testing.T) {
	f := &fakeCluster{primary: "p", roleExists: false}

	result, err := Ensure(context.Background(), f, "loopscale.read_only_reason", "loopdatabases_provisioner")

	if result != ResultRoleMissing || !errors.Is(err, ErrRoleMissing) {
		t.Errorf("Ensure = %q, %v; want %q and ErrRoleMissing", result, err, ResultRoleMissing)
	}
	if g := grants(f); len(g) != 0 {
		t.Errorf("granted to a missing role: %v", g)
	}
}

func TestEnsureFailsWhenTheGrantFails(t *testing.T) {
	f := &fakeCluster{primary: "p", roleExists: true, grantErr: errors.New("permission denied")}

	result, err := Ensure(context.Background(), f, "loopscale.read_only_reason", "loopdatabases_provisioner")

	if result != ResultFailed || err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("Ensure = %q, %v; want %q carrying the cause", result, err, ResultFailed)
	}
}

func TestEnsureFailsWithoutAPrimary(t *testing.T) {
	f := &fakeCluster{primaryErr: errors.New("cluster reports no current primary")}

	result, err := Ensure(context.Background(), f, "loopscale.read_only_reason", "loopdatabases_provisioner")

	if result != ResultFailed || err == nil {
		t.Errorf("Ensure = %q, %v; want %q", result, err, ResultFailed)
	}
	if len(f.queries) != 0 {
		t.Errorf("ran %v without a primary", f.queries)
	}
}

// The names reach SQL: anything but a plain identifier is refused before psql runs.
func TestEnsureRefusesNamesThatAreNotPlainIdentifiers(t *testing.T) {
	for _, tc := range []struct{ parameter, role string }{
		{"loopscale.read_only_reason; DROP TABLE x", "loopdatabases_provisioner"},
		{"loopscale.read_only_reason", `x" TO PUBLIC; --`},
		{"Loopscale.Reason", "loopdatabases_provisioner"},
		{"a.b.c", "loopdatabases_provisioner"},
		{"", "loopdatabases_provisioner"},
		{"loopscale.read_only_reason", ""},
	} {
		f := &fakeCluster{primary: "p", roleExists: true}
		result, err := Ensure(context.Background(), f, tc.parameter, tc.role)
		if result != ResultFailed || !errors.Is(err, ErrInvalidName) {
			t.Errorf("Ensure(%q, %q) = %q, %v; want %q and ErrInvalidName", tc.parameter, tc.role, result, err, ResultFailed)
		}
		if len(f.queries) != 0 {
			t.Errorf("Ensure(%q, %q) ran %v", tc.parameter, tc.role, f.queries)
		}
	}
}
