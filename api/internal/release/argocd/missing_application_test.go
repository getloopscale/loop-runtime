// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argocd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// argoCDLike answers as a live Argo CD does (Observed on staging, chart argo-cd 7.3.11,
// 2026-12-24, getloopscale/loop-runtime#1502): a request without a valid token gets 401; a
// request on an Application the token may not see, which includes one that does not exist,
// gets 403 "permission denied", never 404; and the list filtered by name shows only the
// Applications the token may see. visible lists those; denied are visible ones whose sync
// the token may not run. ignoresNameFilter lists every visible Application whatever the
// name asked, as a server that does not know the filter would.
type argoCDLike struct {
	visible           map[string]bool
	denied            map[string]bool
	ignoresNameFilter bool
}

func (a *argoCDLike) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer good" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"no session information","code":16}`))
		return
	}
	forbidden := func() {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"permission denied","code":7,"message":"permission denied"}`))
	}
	if r.URL.Path == "/api/v1/applications" {
		items := []map[string]any{}
		for name := range a.visible {
			if want := r.URL.Query().Get("name"); want == "" || want == name || a.ignoresNameFilter {
				items = append(items, map[string]any{"metadata": map[string]string{"name": name}})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/v1/applications/")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	name, sub, _ := strings.Cut(rest, "/")
	switch {
	case !a.visible[name]:
		forbidden()
	case sub == "sync" && a.denied[name]:
		forbidden()
	case sub == "operation" && r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusOK)
	default:
		_, _ = w.Write([]byte(`{"metadata":{"name":"` + name + `"},"status":{"sync":{"status":"Synced","revision":"abc"},"health":{"status":"Healthy"}}}`))
	}
}

func argoCDLikeClient(t *testing.T, a *argoCDLike) (*SyncClient, *notifyingProvider) {
	t.Helper()
	srv := httptest.NewServer(a)
	t.Cleanup(srv.Close)
	provider := &notifyingProvider{token: "good"}
	return mustNewSyncClient(t, SyncClientConfig{BaseURL: srv.URL, TokenProvider: provider, Timeout: 5 * time.Second}), provider
}

// The sync of an Application that does not exist reaches the callers as
// ErrSyncApplicationNotFound, so the scale sync loop drops the queued scale and delivery
// leaves the release PENDING, and the token is not taken for an expired one.
func TestTriggerSyncOfAMissingApplicationIsNotFound(t *testing.T) {
	for name, ignoresNameFilter := range map[string]bool{"filtered list": false, "unfiltered list": true} {
		t.Run(name, func(t *testing.T) {
			client, provider := argoCDLikeClient(t, &argoCDLike{visible: map[string]bool{"tn-a-production": true}, ignoresNameFilter: ignoresNameFilter})

			err := client.TriggerSync(context.Background(), "tn-gone-production")

			if !errors.Is(err, deploycontracts.ErrSyncApplicationNotFound) {
				t.Fatalf("err = %v, want ErrSyncApplicationNotFound", err)
			}
			if errors.Is(err, loopruntimeerrors.ErrDeployServiceAuthFailed) {
				t.Errorf("err = %v is also a credential failure", err)
			}
			if provider.failures != 0 {
				t.Errorf("the token provider was told %d times that the token was rejected; the Application is only missing", provider.failures)
			}
		})
	}
}

// A 403 on an Application the token can see is a refusal of that action, not a missing
// Application: the callers keep it as a credential failure.
func TestTriggerSyncTheTokenMayNotRunIsAnAuthFailure(t *testing.T) {
	client, _ := argoCDLikeClient(t, &argoCDLike{
		visible: map[string]bool{"tn-a-production": true},
		denied:  map[string]bool{"tn-a-production": true},
	})

	err := client.TriggerSync(context.Background(), "tn-a-production")

	if !errors.Is(err, loopruntimeerrors.ErrDeployServiceAuthFailed) {
		t.Fatalf("err = %v, want ErrDeployServiceAuthFailed", err)
	}
	if errors.Is(err, deploycontracts.ErrSyncApplicationNotFound) {
		t.Errorf("err = %v says the Application is missing; the token can see it", err)
	}
}

func TestTriggerSyncOfAnApplicationThatExistsSucceeds(t *testing.T) {
	client, _ := argoCDLikeClient(t, &argoCDLike{visible: map[string]bool{"tn-a-production": true}})

	if err := client.TriggerSync(context.Background(), "tn-a-production"); err != nil {
		t.Fatalf("TriggerSync: %v", err)
	}
}

// The reads of a missing Application say so by name, and terminating its operation is
// the no-op it is for an Application without one.
func TestEveryReadOfAMissingApplicationSaysItIsNotFound(t *testing.T) {
	reads := map[string]func(c *SyncClient) error{
		"GetAppStatus": func(c *SyncClient) error {
			_, _, err := c.GetAppStatus(context.Background(), "tn-gone-production", nil)
			return err
		},
		"GetSyncRevision": func(c *SyncClient) error {
			_, err := c.GetSyncRevision(context.Background(), "tn-gone-production")
			return err
		},
		"SyncAppliedSince": func(c *SyncClient) error {
			_, err := c.SyncAppliedSince(context.Background(), "tn-gone-production", time.Now())
			return err
		},
		"ForceReconcile": func(c *SyncClient) error { return c.ForceReconcile(context.Background(), "tn-gone-production") },
	}
	for name, read := range reads {
		t.Run(name, func(t *testing.T) {
			client, provider := argoCDLikeClient(t, &argoCDLike{visible: map[string]bool{"tn-a-production": true}})

			err := read(client)

			if err == nil || !strings.Contains(err.Error(), `"tn-gone-production" not found`) {
				t.Fatalf("err = %v, want it to say the Application is not found", err)
			}
			if errors.Is(err, loopruntimeerrors.ErrDeployServiceAuthFailed) || provider.failures != 0 {
				t.Errorf("err = %v, %d token rejections: a missing Application is not a credential failure", err, provider.failures)
			}
		})
	}
	t.Run("ProbeFailures", func(t *testing.T) {
		client, provider := argoCDLikeClient(t, &argoCDLike{visible: map[string]bool{"tn-a-production": true}})

		_, err := client.ProbeFailures(context.Background(), "tn-gone-production", []string{"web"})

		if err == nil || !strings.Contains(err.Error(), `"tn-gone-production" and lists none`) {
			t.Fatalf("err = %v, want it to say Argo CD lists no Application of that name", err)
		}
		if errors.Is(err, loopruntimeerrors.ErrDeployServiceAuthFailed) || provider.failures != 0 {
			t.Errorf("err = %v, %d token rejections: a missing Application is not a credential failure", err, provider.failures)
		}
	})
	t.Run("TerminateOperation", func(t *testing.T) {
		client, _ := argoCDLikeClient(t, &argoCDLike{visible: map[string]bool{"tn-a-production": true}})
		if err := client.TerminateOperation(context.Background(), "tn-gone-production"); err != nil {
			t.Fatalf("TerminateOperation of a missing Application: %v, want nil", err)
		}
	})
}

// A rejected token is still a credential failure that tells the provider, whatever the
// Application: Argo CD answers 401 before it looks at the name.
func TestARejectedTokenOnAMissingApplicationIsStillAnAuthFailure(t *testing.T) {
	srv := httptest.NewServer(&argoCDLike{visible: map[string]bool{}})
	t.Cleanup(srv.Close)
	provider := &notifyingProvider{token: "expired"}
	client := mustNewSyncClient(t, SyncClientConfig{BaseURL: srv.URL, TokenProvider: provider, Timeout: 5 * time.Second})

	err := client.TriggerSync(context.Background(), "tn-gone-production")

	if !errors.Is(err, loopruntimeerrors.ErrDeployServiceAuthFailed) {
		t.Fatalf("err = %v, want ErrDeployServiceAuthFailed", err)
	}
	if provider.failures == 0 {
		t.Error("the token provider was not told the token was rejected")
	}
}
