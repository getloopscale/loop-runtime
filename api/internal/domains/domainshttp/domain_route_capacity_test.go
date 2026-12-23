// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domainshttp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/manifests"
)

// An app scaled to zero is reached through one InterceptorRoute, which holds a bounded number
// of hosts: the app's own and its custom domains. The domain past that bound is refused when it
// is added, with the limit and the usage, instead of breaking the app's next delivery.
func TestCreateRefusesTheDomainPastWhatAnAppRouteHolds(t *testing.T) {
	limit := manifests.MaxCustomDomainsPerApp
	store := &envDomainStore{inEnvironment: limit}
	limiter := &planOf{plan: "enterprise", limit: 999999}

	w := createDomain(t, store, limiter)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("domain %d of an environment: want 422, got %d body=%s", limit+1, w.Code, w.Body.String())
	}
	if store.created != 0 {
		t.Fatalf("the refused domain was stored %d time(s)", store.created)
	}
	var answer struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Limit   string `json:"limit"`
		Current int    `json:"current"`
		Max     int    `json:"max"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
		t.Fatalf("decode the refusal: %v", err)
	}
	if answer.Code != "DOMAIN_LIMIT_EXCEEDED" || answer.Limit != "custom_domains" || answer.Current != limit || answer.Max != limit {
		t.Fatalf("unexpected refusal: %s", w.Body.String())
	}
	for _, part := range []string{fmt.Sprintf("at most %d custom domains", limit), "production", fmt.Sprintf("has %d", limit), "Remove a domain"} {
		if !strings.Contains(answer.Message, part) {
			t.Errorf("the message %q does not say %q", answer.Message, part)
		}
	}
}

func TestCreateAcceptsTheLastDomainAnAppRouteHolds(t *testing.T) {
	store := &envDomainStore{inEnvironment: manifests.MaxCustomDomainsPerApp - 1}

	w := createDomain(t, store, &planOf{plan: "enterprise", limit: 999999})

	if w.Code != http.StatusCreated {
		t.Fatalf("domain %d of an environment: want 201, got %d body=%s", manifests.MaxCustomDomainsPerApp, w.Code, w.Body.String())
	}
}

// The bound is the platform's, not the plan's: it holds with no plan gate configured.
func TestCreateRefusesTheDomainPastWhatAnAppRouteHoldsWithoutAPlanGate(t *testing.T) {
	store := &envDomainStore{inEnvironment: manifests.MaxCustomDomainsPerApp}

	w := createDomain(t, store, nil)

	if w.Code != http.StatusUnprocessableEntity || store.created != 0 {
		t.Fatalf("want 422 and nothing stored, got %d (stored %d) body=%s", w.Code, store.created, w.Body.String())
	}
}
