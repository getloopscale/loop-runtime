// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Coverage moved out of the parent's coverage_boost_test.go when the family was
// extracted (B-080, slice-38): the lock-timeout predicate and the rollback edge
// cases. Both were reached only from the parent's shared coverage file, which is
// the import direction the routes fence forbids once the family is its own
// package.
package rollbackhttp

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"

	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

// The lock returns the typed ErrLockTimeout, and services wrap it; the handler
// must still answer the typed 503 LOCK_TIMEOUT through errors.As, with no string matching.
func TestRollback_WrappedLockTimeoutIs503LockTimeout(t *testing.T) {
	projects := &fakeRollbackProjectStore{project: &ports.ProjectResult{ID: "p1", Name: "my-api"}}
	svc := &fakeRollbackService{err: fmt.Errorf("rollback: %w", loopruntimeerrors.ErrLockTimeout)}
	h := NewRollbackHandler(projects, svc, "dev.getloopscale.com")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/my-api/rollback", bytes.NewBufferString(`{"environment":"production"}`))
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	req = routestest.WithChiParam(req, "name", "my-api")
	w := httptest.NewRecorder()

	h.Create(w, req)

	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "LOCK_TIMEOUT") {
		t.Fatalf("want 503 LOCK_TIMEOUT, got %d body=%s", w.Code, w.Body.String())
	}
}

// An error that merely mentions "lock timeout" is not one: it is unexpected,
// and answers 500 rather than being guessed into a retryable 503.
func TestRollback_ErrorMentioningLockTimeoutIsNotOne(t *testing.T) {
	projects := &fakeRollbackProjectStore{project: &ports.ProjectResult{ID: "p1", Name: "my-api"}}
	svc := &fakeRollbackService{err: errors.New("upstream said: lock timeout")}
	h := NewRollbackHandler(projects, svc, "dev.getloopscale.com")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/my-api/rollback", bytes.NewBufferString(`{"environment":"production"}`))
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	req = routestest.WithChiParam(req, "name", "my-api")
	w := httptest.NewRecorder()

	h.Create(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("want 500 for an untyped error, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestRollback_MissingProjectName(t *testing.T) {
	h := NewRollbackHandler(&fakeRollbackProjectStore{}, &fakeRollbackService{}, "dev.getloopscale.com")

	body := `{"environment":"production"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects//rollback", bytes.NewBufferString(body))
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	w := httptest.NewRecorder()

	h.Create(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestRollback_InvalidBody(t *testing.T) {
	h := NewRollbackHandler(
		&fakeRollbackProjectStore{project: &ports.ProjectResult{ID: "p1", Name: "my-api"}},
		&fakeRollbackService{},
		"dev.getloopscale.com",
	)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/my-api/rollback", bytes.NewBufferString("not-json"))
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	req = routestest.WithChiParam(req, "name", "my-api")
	w := httptest.NewRecorder()

	h.Create(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestRollback_InternalError(t *testing.T) {
	h := NewRollbackHandler(
		&fakeRollbackProjectStore{project: &ports.ProjectResult{ID: "p1", Name: "my-api"}},
		&fakeRollbackService{err: errors.New("database exploded")},
		"dev.getloopscale.com",
	)

	body := `{"environment":"production"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/my-api/rollback", bytes.NewBufferString(body))
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	req = routestest.WithChiParam(req, "name", "my-api")
	w := httptest.NewRecorder()

	h.Create(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d body=%s", w.Code, w.Body.String())
	}
}
