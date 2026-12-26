// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// answeringKubectl answers each command from answers, keyed by its arguments joined with spaces;
// any other command fails as kubectl does on a missing object.
func answeringKubectl(answers map[string]string) Kubectl {
	return func(_ context.Context, args ...string) (string, error) {
		if out, ok := answers[strings.Join(args, " ")]; ok {
			return out, nil
		}
		return "", fmt.Errorf("kubectl %s: exit status 1: Error from server (NotFound)", strings.Join(args, " "))
	}
}

const credentialsCommand = "--context core -n loop-runtime-system get clustercredentials.runtime.getloopscale.com -o json"

func credentialList(t *testing.T, items ...map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"items": items})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func credential(name, cell string, connected bool) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": name},
		"spec":     map[string]any{"cellID": cell},
		"status":   map[string]any{"connected": connected},
	}
}

func TestPlatformCellsListsEveryCellOfTheClusterCredentialsOnce(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{credentialsCommand: credentialList(t,
		credential("build", "", true),
		credential("cell-1-runtime", "cell-1", false),
		credential("cell-0-runtime", "cell-0", true),
		credential("cell-0-extra", "cell-0", true),
	)})

	cells, err := PlatformCells(context.Background(), kubectl, "core")
	if err != nil {
		t.Fatal(err)
	}
	want := []PlatformCell{{ID: "cell-0", Connected: true, Delivery: "GitOps"}, {ID: "cell-1", Connected: false, Delivery: "GitOps"}}
	if !reflect.DeepEqual(cells, want) {
		t.Fatalf("cells = %+v, want %+v", cells, want)
	}
}

// A cell is disconnected when any of its credentials is: the platform cannot deploy there
// through that one.
func TestPlatformCellsReportsACellWithOneDisconnectedCredentialAsDisconnected(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{credentialsCommand: credentialList(t,
		credential("cell-0-a", "cell-0", true),
		credential("cell-0-b", "cell-0", false),
	)})

	cells, err := PlatformCells(context.Background(), kubectl, "core")
	if err != nil {
		t.Fatal(err)
	}
	if len(cells) != 1 || cells[0].Connected {
		t.Fatalf("cells = %+v, want cell-0 disconnected", cells)
	}
}

// The every-cell journey deploys through Argo CD, which a cell the operator delivers refuses:
// it covers the GitOps cells, and the cell-operator-deploy journey covers the others.
func TestTheEveryCellJourneyDeploysOnlyOnTheGitOpsCells(t *testing.T) {
	operator := credential("cell-1", "cell-1", true)
	operator["spec"].(map[string]any)["delivery"] = "Operator"
	kubectl := answeringKubectl(map[string]string{credentialsCommand: credentialList(t,
		credential("cell-0", "cell-0", true), operator)})

	cells, err := PlatformCells(context.Background(), kubectl, "core")
	if err != nil {
		t.Fatal(err)
	}
	gitops, err := GitOpsCells(cells)
	if err != nil {
		t.Fatal(err)
	}
	if want := []PlatformCell{{ID: "cell-0", Connected: true, Delivery: "GitOps"}}; !reflect.DeepEqual(gitops, want) {
		t.Fatalf("GitOps cells = %+v, want %+v", gitops, want)
	}
	if _, err := GitOpsCells([]PlatformCell{{ID: "cell-1", Connected: true, Delivery: "Operator"}}); err == nil {
		t.Fatal("no GitOps cell, and no error: the journey would deploy nowhere and pass")
	}
}

func TestPlatformCellsFailsWithoutACell(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{credentialsCommand: credentialList(t, credential("build", "", true))})

	if _, err := PlatformCells(context.Background(), kubectl, "core"); err == nil {
		t.Fatal("no cell, and no error: the journey would deploy nowhere and pass")
	}
}

func TestCellsWithoutCredentialNamesTheContextsTheAPICannotPlaceOn(t *testing.T) {
	cells := []PlatformCell{{ID: "cell-0", Connected: true}}

	missing := CellsWithoutCredential(cells, []string{"cell-0", "cell-1"})

	if !reflect.DeepEqual(missing, []string{"cell-1"}) {
		t.Fatalf("missing = %v, want [cell-1]", missing)
	}
}

const adminSecretCommand = "--context core -n loop-runtime-system get secret loop-runtime-api-admin -o jsonpath={.data.LOOP_RUNTIME_ADMIN_SERVICE_AUTH_SECRET}"

func TestAdminServiceSecretReadsTheKeyOfTheAdminSecret(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{adminSecretCommand: base64.StdEncoding.EncodeToString([]byte("operator-secret"))})

	got, err := AdminServiceSecret(context.Background(), kubectl, "core")
	if err != nil {
		t.Fatal(err)
	}
	if got != "operator-secret" {
		t.Fatalf("secret = %q", got)
	}
}

func TestAdminServiceSecretFailsOnAnEmptyKeyNamingTheSecret(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{adminSecretCommand: ""})

	_, err := AdminServiceSecret(context.Background(), kubectl, "core")
	if err == nil || !strings.Contains(err.Error(), "loop-runtime-api-admin") {
		t.Fatalf("err = %v, want one that names loop-runtime-api-admin", err)
	}
}

func TestPinTenantSendsTheOperatorSecretAndReturnsTheMove(t *testing.T) {
	var got struct {
		path, method, auth string
		body               map[string]string
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.method, got.auth = r.URL.Path, r.Method, r.Header.Get("X-Service-Auth")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got.body)
		_, _ = io.WriteString(w, `{"tenant_id":"tn-a","previous_cell":"cell-0","new_cell":"cell-1","updated":true}`)
	}))
	defer server.Close()

	moved, err := PinTenant(context.Background(), server.Client(), server.URL+"/", "operator-secret", "tn-a", "cell-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.method != http.MethodPost || got.path != "/api/v1/admin/tenants/pin" {
		t.Errorf("request = %s %s", got.method, got.path)
	}
	if got.auth != "operator-secret" {
		t.Errorf("X-Service-Auth = %q", got.auth)
	}
	if !reflect.DeepEqual(got.body, map[string]string{"tenant_id": "tn-a", "cell_id": "cell-1"}) {
		t.Errorf("body = %v", got.body)
	}
	if moved != (PinnedTenant{TenantID: "tn-a", PreviousCell: "cell-0", NewCell: "cell-1", Updated: true}) {
		t.Errorf("answer = %+v", moved)
	}
}

func TestPinTenantRefusalGivesTheStatusAndAnswerButNotTheSecret(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"code":"cell_not_pinnable","message":"cell cell-1 is draining"}`, http.StatusConflict)
	}))
	defer server.Close()

	_, err := PinTenant(context.Background(), server.Client(), server.URL, "operator-secret", "tn-a", "cell-1")

	if err == nil {
		t.Fatal("a 409 was taken for a pin")
	}
	for _, want := range []string{"409", "cell_not_pinnable", "cell-1"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
	if strings.Contains(err.Error(), "operator-secret") {
		t.Errorf("error %q carries the operator secret", err)
	}
}

// The admin routes answer 404 while LOOP_RUNTIME_ADMIN_API is off: the error says so instead
// of reading as a missing tenant.
func TestPinTenantNamesTheAdminFlagOnA404WithoutABody(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	_, err := PinTenant(context.Background(), server.Client(), server.URL, "s", "tn-a", "cell-1")

	if err == nil || !strings.Contains(err.Error(), "LOOP_RUNTIME_ADMIN_API") {
		t.Fatalf("err = %v, want one that names LOOP_RUNTIME_ADMIN_API", err)
	}
}

func TestTenantCellReadsTheTenantResource(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		"--context core -n loop-runtime-system get tenants.runtime.getloopscale.com tn-a -o jsonpath={.spec.cellID}": "cell-1",
	})

	cell, err := TenantCell(context.Background(), kubectl, "core", "tn-a")
	if err != nil || cell != "cell-1" {
		t.Fatalf("cell = %q, err = %v", cell, err)
	}
}

// jwtWith is an unsigned token carrying claims, as the journey reads one: it never verifies.
func jwtWith(t *testing.T, claims map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(raw) + ".c2ln"
}

// The journey pins the new team before it creates a project, so it reads the team from the
// token the session was exchanged for, either at the top level or under ext.
func TestTokenTenantReadsTheTeamOfTheToken(t *testing.T) {
	for name, claims := range map[string]map[string]any{
		"top level": {"tenant_id": "tn-ana", "sub": "u-1"},
		"under ext": {"sub": "u-1", "ext": map[string]any{"tenant_id": "tn-ana"}},
	} {
		got, err := TokenTenant(jwtWith(t, claims))
		if err != nil || got != "tn-ana" {
			t.Errorf("%s: TokenTenant = %q, %v; want tn-ana", name, got, err)
		}
	}
}

// A token that names no team, or is not a JWT, is an error: pinning an empty tenant id would
// fail later with a reason that hides this one.
func TestTokenTenantFailsWithoutATeam(t *testing.T) {
	for name, token := range map[string]string{
		"no team":        jwtWith(t, map[string]any{"sub": "u-1"}),
		"not a JWT":      "opaque-token",
		"claims not b64": "e30.!!!.c2ln",
	} {
		if got, err := TokenTenant(token); err == nil {
			t.Errorf("%s: TokenTenant = %q, want an error", name, got)
		}
	}
}

func TestCellsRunningRolloutListsOnlyTheCellsThatHaveIt(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		"--context cell-1 -n ns get rollouts.argoproj.io app -o name --ignore-not-found": "rollout.argoproj.io/app",
		"--context cell-0 -n ns get rollouts.argoproj.io app -o name --ignore-not-found": "",
	})

	cells, err := CellsRunningRollout(context.Background(), kubectl, []string{"cell-0", "cell-1"}, "ns", "app")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cells, []string{"cell-1"}) {
		t.Fatalf("cells = %v, want [cell-1]", cells)
	}
}

// A cell whose API does not answer is an error, never a cell without the Rollout.
func TestCellsRunningRolloutFailsOnACellItCannotRead(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		"--context cell-0 -n ns get rollouts.argoproj.io app -o name --ignore-not-found": "rollout.argoproj.io/app",
	})

	_, err := CellsRunningRollout(context.Background(), kubectl, []string{"cell-0", "cell-1"}, "ns", "app")

	if err == nil || !strings.Contains(err.Error(), "cell-1") {
		t.Fatalf("err = %v, want one that names cell-1", err)
	}
}

func TestJoinCellFailuresKeepsEveryCellsError(t *testing.T) {
	err := JoinCellFailures(map[string]error{"cell-1": errors.New("build failed"), "cell-0": nil, "cell-2": errors.New("pin refused")})

	if err == nil {
		t.Fatal("two cells failed, and no error")
	}
	if got := err.Error(); !strings.Contains(got, "cell-1: build failed") || !strings.Contains(got, "cell-2: pin refused") || strings.Contains(got, "cell-0") {
		t.Fatalf("err = %q", got)
	}
	if JoinCellFailures(map[string]error{"cell-0": nil}) != nil {
		t.Fatal("no cell failed, and an error")
	}
}
