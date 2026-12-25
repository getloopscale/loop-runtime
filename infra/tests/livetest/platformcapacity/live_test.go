// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/dogfood"
)

func TestTenantIDFromToken(t *testing.T) {
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"tenant_id":"t-42","sub":"x"}`))
	if got, err := TenantIDFromToken("h." + claims + ".s"); err != nil || got != "t-42" {
		t.Errorf("TenantIDFromToken = %q, %v", got, err)
	}
	for _, bad := range []string{"not-a-jwt", "h." + base64.RawURLEncoding.EncodeToString([]byte(`{}`)) + ".s"} {
		if _, err := TenantIDFromToken(bad); err == nil {
			t.Errorf("%q gave a tenant", bad)
		}
	}
}

func TestSQLPlanSetter_RunsValidatesSQLInThePodAndChecksTheAnswer(t *testing.T) {
	var args []string
	var sql string
	setter := SQLPlanSetter{Context: "core", Namespace: "loop-runtime-system", Pod: "capacity-sql",
		Exec: func(_ context.Context, stdin []byte, name string, a ...string) (string, error) {
			args, sql = append([]string{name}, a...), string(stdin)
			return "pro\nINSERT 0 1\n", nil
		}}
	if err := setter.Set(context.Background(), "t-1", "pro"); err != nil {
		t.Fatal(err)
	}
	line := strings.Join(args, " ")
	for _, want := range []string{"kubectl --context core -n loop-runtime-system exec -i capacity-sql -- psql", "-v tenant=t-1", "-v plan=pro", "ON_ERROR_STOP=1"} {
		if !strings.Contains(line, want) {
			t.Errorf("%q lacks %q", line, want)
		}
	}
	// The values reach psql as variables, quoted by psql, never spliced into the SQL.
	if !strings.Contains(sql, ":'plan'") || !strings.Contains(sql, ":'tenant'") || strings.Contains(sql, "t-1") {
		t.Errorf("sql %s", sql)
	}

	setter.Exec = func(context.Context, []byte, string, ...string) (string, error) { return "", nil }
	if err := setter.Set(context.Background(), "t-2", "pro"); err == nil {
		t.Error("a tenant the database does not have got a plan")
	}
}

// platformStub answers the deploy path of the API and serves the app it deploys.
func platformStub(t *testing.T, projectStatus int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var polls atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch key := r.Method + " " + r.URL.Path; key {
		case "POST /engine/api/v1/projects":
			w.WriteHeader(projectStatus)
			_, _ = w.Write([]byte(`{"team":"t-1","code":"projects-exceed-plan"}`))
		case "POST /engine/api/v1/source/upload":
			_, _ = w.Write([]byte(`{"commit_sha":"ch-abababababababababababababababababababababababababababababababab","source_digest":"abababababababababababababababababababababababababababababababab","source_size":42,"apps":["web"]}`))
		case "POST /engine/api/v1/builds":
			_, _ = w.Write([]byte(`{"build_id":"b-1"}`))
		case "GET /engine/api/v1/builds/b-1":
			if polls.Add(1) < 2 {
				_, _ = w.Write([]byte(`{"status":"BUILDING"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"SUCCEEDED"}`))
		case "GET /engine/api/v1/projects/cap001/status":
			_, _ = w.Write([]byte(`{"url":"` + srv.URL + `/app","active_release":{"id":"r-1","build_id":"b-1","status":"ACTIVE"}}`))
		case "GET /app/health":
			_, _ = w.Write([]byte(`ok`))
		default:
			t.Errorf("unexpected %s", key)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &polls
}

func stubTenant(srv *httptest.Server) Tenant {
	env := dogfood.Env{CloudBaseURL: srv.URL, HTTPClient: srv.Client()}
	return Tenant{Index: 0, TenantID: "t-1", Handle: &liveTenant{env: env, token: "token-1"}}
}

func TestLiveDeployer_DeploysThroughEveryPhaseAndMeasuresThem(t *testing.T) {
	srv, polls := platformStub(t, http.StatusCreated)
	d := NewLiveDeployer(dogfood.Env{CloudBaseURL: srv.URL, HTTPClient: srv.Client()})
	d.PollInterval = 10 * time.Millisecond

	res := d.Deploy(context.Background(), stubTenant(srv), "cap001")

	if !res.OK || res.URL != srv.URL+"/app" || polls.Load() < 2 || res.TimeToActive < res.Build {
		t.Errorf("deploy = %+v after %d build polls", res, polls.Load())
	}
}

func TestLiveDeployer_APlanRefusalIsClassifiedAndNotRetriedElsewhere(t *testing.T) {
	srv, _ := platformStub(t, http.StatusPaymentRequired)
	d := NewLiveDeployer(dogfood.Env{CloudBaseURL: srv.URL, HTTPClient: srv.Client()})

	res := d.Deploy(context.Background(), stubTenant(srv), "cap001")

	if res.OK || res.Phase != "create-project" || res.HTTPStatus != 402 || res.Class != FailurePlanLimit {
		t.Errorf("deploy = %+v", res)
	}
}
