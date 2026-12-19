// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/dogfood"
)

// The binding of a run to an environment, through its public API as a customer reaches it.

// ProbeEnvironment is the environment every app of the run is deployed to.
const ProbeEnvironment = "production"

// liveTenant is the Handle of a tenant: its browser, which holds the Kratos session, and the
// token the session was last exchanged for.
type liveTenant struct {
	env     dogfood.Env
	browser *dogfood.Browser
	mu      sync.Mutex
	token   string
}

// exchange trades the session for a new token. The console allows 10 a minute per address,
// and ExchangeSession waits out a 429.
func (t *liveTenant) exchange(ctx context.Context) error {
	answer, err := t.browser.ExchangeSession(ctx, t.env)
	if err != nil {
		return fmt.Errorf("exchange the session for a token: %w", err)
	}
	token, _ := answer.JSON()["access_token"].(string)
	if answer.Status != http.StatusOK || token == "" {
		return fmt.Errorf("exchange the session for a token: HTTP %d", answer.Status)
	}
	t.mu.Lock()
	t.token = token
	t.mu.Unlock()
	return nil
}

// call runs fn with the tenant's engine. A token that expired during the run (401) is
// exchanged again once, and fn retried.
func (t *liveTenant) call(ctx context.Context, fn func(*dogfood.Engine) error) error {
	t.mu.Lock()
	engine := dogfood.NewEngine(t.env, t.token)
	t.mu.Unlock()
	err := fn(engine)
	var refusal *dogfood.EngineRefusal
	if !errors.As(err, &refusal) || refusal.Status != http.StatusUnauthorized {
		return err
	}
	if xerr := t.exchange(ctx); xerr != nil {
		return errors.Join(err, xerr)
	}
	t.mu.Lock()
	engine = dogfood.NewEngine(t.env, t.token)
	t.mu.Unlock()
	return fn(engine)
}

// PlanSetter puts a tenant on a plan.
type PlanSetter func(ctx context.Context, tenantID, plan string) error

// LiveTenants signs tenants up through the console's registration, as a customer does, and
// deletes them through the API and Kratos.
type LiveTenants struct {
	Env dogfood.Env
	// RunID tells this run's addresses from another's.
	RunID          string
	Plan           string
	SetPlan        PlanSetter
	KratosAdminURL string
}

// Email is the address of the run's tenant number index, at Resend's delivery sink: the
// verification mail is accepted and delivered nowhere.
func (l LiveTenants) Email(index int) string {
	return fmt.Sprintf("delivered+lscap-%s-t%03d@resend.dev", l.RunID, index)
}

// Create signs tenant index up, exchanges its session for a token and puts its team on the
// run's plan. What it made before a failure is in the Tenant it returns.
func (l LiveTenants) Create(ctx context.Context, index int) (Tenant, error) {
	t := Tenant{Index: index, Email: l.Email(index)}
	password, err := dogfood.NewPassword()
	if err != nil {
		return t, err
	}
	browser, answer, err := dogfood.SignUp(ctx, l.Env, t.Email, password)
	if err != nil {
		return t, fmt.Errorf("sign up %s: %w", t.Email, err)
	}
	if answer.Status != http.StatusOK {
		return t, fmt.Errorf("sign up %s: the registration answered HTTP %d", t.Email, answer.Status)
	}
	if t.IdentityID, err = browser.IdentityID(ctx, l.Env); err != nil {
		return t, err
	}
	handle := &liveTenant{env: l.Env, browser: browser}
	t.Handle = handle
	if err := handle.exchange(ctx); err != nil {
		return t, err
	}
	if t.TenantID, err = TenantIDFromToken(handle.token); err != nil {
		return t, err
	}
	if err := l.SetPlan(ctx, t.TenantID, l.Plan); err != nil {
		return t, fmt.Errorf("put tenant %s on the %s plan: %w", t.TenantID, l.Plan, err)
	}
	return t, nil
}

// Delete asks for the deletion of the tenant's team and deletes its identity. Both are
// tried; a team or an identity already gone counts as deleted.
func (l LiveTenants) Delete(ctx context.Context, t Tenant) error {
	var errs []error
	if handle, ok := t.Handle.(*liveTenant); ok && t.TenantID != "" {
		errs = append(errs, handle.call(ctx, func(e *dogfood.Engine) error { return e.DeleteTenant(ctx, t.TenantID) }))
	}
	if t.IdentityID != "" {
		errs = append(errs, dogfood.DeleteIdentity(ctx, l.Env.HTTPClient, l.KratosAdminURL, t.IdentityID))
	}
	return errors.Join(errs...)
}

// TenantIDFromToken reads the tenant_id claim of a token. The token is not verified: the
// API did that when it minted it.
func TenantIDFromToken(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("the token is not a JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", fmt.Errorf("the token's claims: %w", err)
	}
	var claims struct {
		TenantID string `json:"tenant_id"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil || claims.TenantID == "" {
		return "", errors.New("the token names no tenant_id")
	}
	return claims.TenantID, nil
}

// SQLPlanSetter writes the tenant's subscription in the platform's database from a pod that
// reaches it (Pod, in Namespace of the cluster Context), as infra/validate/validate.sh's
// set_plan does.
type SQLPlanSetter struct {
	Context, Namespace, Pod string
	// Exec runs a command with standard input; nil runs it on this machine.
	Exec func(ctx context.Context, stdin []byte, name string, args ...string) (string, error)
}

const setPlanSQL = `INSERT INTO subscriptions (id, tenant_id, account_id, plan, status)
SELECT 'sub-capacity-' || id, id, account_id, :'plan', 'active' FROM tenants WHERE id = :'tenant'
ON CONFLICT (account_id) DO UPDATE SET plan = EXCLUDED.plan, status = 'active', updated_at = now()
RETURNING plan;
`

// Set puts tenantID on plan, and fails unless the database answers the plan back.
func (s SQLPlanSetter) Set(ctx context.Context, tenantID, plan string) error {
	run := s.Exec
	if run == nil {
		run = hostExec
	}
	out, err := run(ctx, []byte(setPlanSQL), "kubectl", "--context", s.Context, "-n", s.Namespace, "exec", "-i", s.Pod, "--",
		"psql", "--no-psqlrc", "-At", "-v", "ON_ERROR_STOP=1", "-v", "tenant="+tenantID, "-v", "plan="+plan)
	if err != nil {
		return err
	}
	if first, _, _ := strings.Cut(strings.TrimSpace(out), "\n"); first != plan {
		return fmt.Errorf("tenant %s is not in the database; its plan was not set (psql answered %q)", tenantID, first)
	}
	return nil
}

func hostExec(ctx context.Context, stdin []byte, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", name, args[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// LiveDeployer deploys the probe app (infra/tests/livetest/dogfood/fixtures/env-probe) to a
// project of its own: the project, a source upload, a build, the release ACTIVE and the
// public URL answering 200 on /health, as the CLI and the console do.
type LiveDeployer struct {
	Env                                      dogfood.Env
	BuildTimeout, ReleaseTimeout, URLTimeout time.Duration
	PollInterval                             time.Duration
}

// NewLiveDeployer bounds each phase by the API's own limits: a running build is reaped at
// 30 minutes and a release at 10 (api/internal/config/config.go).
func NewLiveDeployer(env dogfood.Env) LiveDeployer {
	return LiveDeployer{Env: env, BuildTimeout: 30 * time.Minute, ReleaseTimeout: 10 * time.Minute, URLTimeout: 5 * time.Minute, PollInterval: 5 * time.Second}
}

// Deploy deploys the probe app to project and measures each phase.
func (d LiveDeployer) Deploy(ctx context.Context, t Tenant, project string) DeployResult {
	handle, ok := t.Handle.(*liveTenant)
	if !ok {
		return DeployResult{Phase: "create-project", Error: "the tenant was not signed up"}
	}
	fail := func(phase string, err error) DeployResult {
		res := DeployResult{Phase: phase, Error: err.Error()}
		var refusal *dogfood.EngineRefusal
		if errors.As(err, &refusal) {
			res.HTTPStatus = refusal.Status
		}
		res.Class = ClassifyFailure(phase, res.HTTPStatus, res.Error)
		return res
	}
	started := time.Now()
	if err := handle.call(ctx, func(e *dogfood.Engine) error { _, err := e.CreateProject(ctx, project); return err }); err != nil {
		return fail("create-project", err)
	}
	manifest, err := dogfood.ProbeAppManifest(project)
	if err != nil {
		return fail("upload", err)
	}
	bundle, err := dogfood.ProbeAppBundle(project)
	if err != nil {
		return fail("upload", err)
	}
	var sourceID, buildID string
	if err := handle.call(ctx, func(e *dogfood.Engine) error { sourceID, err = e.UploadSource(ctx, manifest, bundle); return err }); err != nil {
		return fail("upload", err)
	}
	request := map[string]any{
		"project_id": project, "environment": ProbeEnvironment, "commit_sha": sourceID,
		"apps": []map[string]any{{"name": dogfood.ProbeApp, "type": "server", "runtime": "node", "port": dogfood.ProbePort, "start": "node server.js"}},
	}
	if err := handle.call(ctx, func(e *dogfood.Engine) error { buildID, err = e.SubmitBuild(ctx, request); return err }); err != nil {
		return fail("submit-build", err)
	}
	submitted := time.Now()

	var buildFailure string
	err = dogfood.WaitFor(ctx, "build "+buildID, d.BuildTimeout, d.PollInterval, func(ctx context.Context) (bool, string) {
		var build dogfood.Build
		if err := handle.call(ctx, func(e *dogfood.Engine) error { build, err = e.GetBuild(ctx, buildID); return err }); err != nil {
			return false, err.Error()
		}
		switch dogfood.BuildOutcome(build.Status) {
		case "succeeded":
			return true, ""
		case "failed":
			buildFailure = fmt.Sprintf("build %s ended %s: %s", buildID, build.Status, build.Error)
			return true, ""
		}
		return false, "status " + build.Status
	})
	if buildFailure != "" {
		return DeployResult{Phase: "build", Error: buildFailure, Class: FailureBuild}
	}
	if err != nil {
		return fail("build", err)
	}
	built := time.Now()

	var appURL string
	err = dogfood.WaitFor(ctx, "the release of build "+buildID+" becomes the active one", d.ReleaseTimeout, d.PollInterval, func(ctx context.Context) (bool, string) {
		var status dogfood.ProjectStatus
		if err := handle.call(ctx, func(e *dogfood.Engine) error { status, err = e.Status(ctx, project, ProbeEnvironment); return err }); err != nil {
			return false, err.Error()
		}
		if status.ActiveRelease == nil || status.ActiveRelease.BuildID != buildID {
			return false, "not active yet, sync " + status.SyncStatus
		}
		appURL = status.URL
		return appURL != "", "the active release has no URL"
	})
	if err != nil {
		return fail("release", err)
	}
	released := time.Now()

	err = dogfood.WaitFor(ctx, "GET "+appURL+"/health answers 200", d.URLTimeout, d.PollInterval, func(ctx context.Context) (bool, string) {
		status, err := dogfood.CallApp(ctx, d.Env.HTTPClient, appURL, "/health")
		if err != nil {
			return false, err.Error()
		}
		return status == http.StatusOK, fmt.Sprintf("HTTP %d", status)
	})
	if err != nil {
		return fail("url", err)
	}
	return DeployResult{OK: true, URL: appURL, TimeToActive: time.Since(started), Build: built.Sub(submitted), Release: released.Sub(built)}
}

// DeleteProject deletes the app's project; one already gone counts as deleted.
func (d LiveDeployer) DeleteProject(ctx context.Context, t Tenant, project string) error {
	handle, ok := t.Handle.(*liveTenant)
	if !ok {
		return fmt.Errorf("project %s: the tenant has no session to delete it with", project)
	}
	return handle.call(ctx, func(e *dogfood.Engine) error { return e.DeleteProject(ctx, project) })
}
