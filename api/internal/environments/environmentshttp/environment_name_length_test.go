// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environmentshttp

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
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

// getloopscale/loop-runtime#434: the namespace is loop-runtime-<tenant>-<project>-<environment>
// and Kubernetes caps it at 63 characters. A name that passed the 63-character rule for the
// name alone reached AddEnvironment, failed there and answered 500 INTERNAL_ERROR.
func TestCreateRefusesAnEnvironmentNameWhoseNamespaceWouldPass63Characters(t *testing.T) {
	tenant := routestest.DefaultUserContext().TenantID
	project := "staging-validate"
	// loop-runtime- + tenant + - + project + - + environment = 63.
	longest := 63 - len("loop-runtime-") - len(tenant) - len(project) - 2
	tooLong := "e" + strings.Repeat("x", longest)

	mgr := &countingEnvMgr{}
	preparer := &recordingPathPreparer{}
	h := NewEnvironmentHandler(mgr).WithGitOpsPathPreparer(preparer)

	w := createEnvironment(h, `{"name":"`+tooLong+`","project":"`+project+`"}`)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	raw := w.Body.String()
	if !strings.Contains(raw, "INVALID_NAME") {
		t.Errorf("body = %s, want code INVALID_NAME", raw)
	}
	if want := "at most " + strconv.Itoa(longest) + " characters"; !strings.Contains(raw, want) {
		t.Errorf("body = %s, want it to name the limit (%q)", raw, want)
	}
	if mgr.adds != 0 {
		t.Errorf("AddEnvironment called %d times, want 0", mgr.adds)
	}
	if len(preparer.calls) != 0 {
		t.Errorf("GitOps path prepared for a refused name: %v", preparer.calls)
	}
}

// The longest name that fits is still created.
func TestCreateAcceptsTheLongestEnvironmentNameThatFitsTheNamespace(t *testing.T) {
	tenant := routestest.DefaultUserContext().TenantID
	project := "staging-validate"
	longest := 63 - len("loop-runtime-") - len(tenant) - len(project) - 2
	name := "e" + strings.Repeat("x", longest-1)

	h := NewEnvironmentHandler(&countingEnvMgr{})
	w := createEnvironment(h, `{"name":"`+name+`","project":"`+project+`"}`)

	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", w.Code, w.Body.String())
	}
}
