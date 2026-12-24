// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environmentshttp

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// countingEnvMgr records whether the handler went as far as adding the environment, and
// refuses a namespace that does not fit the way the Tenant CR manager does.
type countingEnvMgr struct {
	fakeEnvMgr
	adds int
}

func (m *countingEnvMgr) AddEnvironment(ctx context.Context, tenantID, project, name string) error {
	m.adds++
	if _, err := naming.Namespace(tenantID, project, name); err != nil {
		return fmt.Errorf("k8s: AddEnvironment(%q, %q, %q): %w", tenantID, project, name, err)
	}
	return m.fakeEnvMgr.AddEnvironment(ctx, tenantID, project, name)
}

// The namespace cuts the project and environment text and keeps them apart by a hash
// (getloopscale/loop-runtime#1387), so the longest environment name the name rule allows
// is created even in a long project. Before, the namespace had to hold all of
// loop-runtime-<tenant>-<project>-<environment>, and this name was refused (#434).
func TestCreateAcceptsALongEnvironmentNameInALongProject(t *testing.T) {
	name := "e" + strings.Repeat("x", 62)
	project := strings.Repeat("p", 40)

	mgr := &countingEnvMgr{}
	h := NewEnvironmentHandler(mgr)
	w := createEnvironment(h, `{"name":"`+name+`","project":"`+project+`"}`)

	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", w.Code, w.Body.String())
	}
	if mgr.adds != 1 {
		t.Errorf("AddEnvironment called %d times, want 1", mgr.adds)
	}
}

// A tenant id too long to leave room for the namespace hash is refused with 400 before
// the GitOps path or the Tenant CR is touched, not with the 500 of a failed
// AddEnvironment.
func TestCreateRefusesAnEnvironmentWhoseTenantLeavesNoRoomForTheNamespace(t *testing.T) {
	uc := routestest.DefaultUserContext()
	uc.TenantID = "tn-" + strings.Repeat("a", 40)

	mgr := &countingEnvMgr{}
	preparer := &recordingPathPreparer{}
	h := NewEnvironmentHandler(mgr).WithGitOpsPathPreparer(preparer)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/environments", bytes.NewBufferString(`{"name":"qa","project":"web"}`))
	req = routestest.WithAuth(req, uc)
	w := httptest.NewRecorder()
	h.Create(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "INVALID_NAME") {
		t.Errorf("body = %s, want code INVALID_NAME", w.Body.String())
	}
	if mgr.adds != 0 || len(preparer.calls) != 0 {
		t.Errorf("AddEnvironment calls = %d, GitOps paths = %v, want none", mgr.adds, preparer.calls)
	}
}
