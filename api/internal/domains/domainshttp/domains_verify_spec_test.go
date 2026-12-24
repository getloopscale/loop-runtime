// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domainshttp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/gorillamux"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

// The 409 the verify endpoint answers when the domain moved on during the lookup is part of
// the published contract, so a client generated from engine.yaml expects it (#1364).
func TestDomains_Verify_TheConflictAnswerIsInTheSpec(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromFile("../../../openapi/engine.yaml")
	if err != nil {
		t.Fatal(err)
	}
	router, err := gorillamux.NewRouter(doc)
	if err != nil {
		t.Fatal(err)
	}
	store := &fakeDomainStore{
		domain:       &CustomDomain{ID: "dom-1", Domain: "example.com", Status: "pending_verification", VerificationToken: "t"},
		updateVerErr: fmt.Errorf("domain store: verify example.com: %w", ports.ErrDomainStatusChanged),
	}
	h := NewDomainHandler(store, &fakeDomainVerifier{verified: true}, &fakeDomainValidator{}, "apps.dev.getloopscale.app")

	req := httptest.NewRequest(http.MethodPost, "http://engine.test/api/v1/domains/example.com/verify", nil)
	route, pathParams, err := router.FindRoute(req)
	if err != nil {
		t.Fatalf("engine.yaml has no route for the verify endpoint: %v", err)
	}
	authed := routestest.WithChiParam(routestest.WithAuth(req, routestest.DefaultUserContext()), "domain", "example.com")
	w := httptest.NewRecorder()
	h.Verify(w, authed)
	if w.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d body=%s", w.Code, w.Body.String())
	}

	in := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{Request: req, PathParams: pathParams, Route: route},
		Status:                 w.Code,
		Header:                 w.Header(),
		Options:                &openapi3filter.Options{IncludeResponseStatus: true},
	}
	in.SetBodyBytes(w.Body.Bytes())
	if err := openapi3filter.ValidateResponse(context.Background(), in); err != nil {
		t.Fatalf("the 409 does not conform to engine.yaml: %v", err)
	}
}
