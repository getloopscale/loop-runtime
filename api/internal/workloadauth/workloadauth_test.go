// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package workloadauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	authnv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const loopdatabases = "system:serviceaccount:loop-runtime-data-plane:loopdatabases"

// fakeReviewer answers for the tokens it knows and records the audience it was asked for.
type fakeReviewer struct {
	tokens   map[string]string
	err      error
	audience string
}

func (f *fakeReviewer) Review(_ context.Context, token, audience string) (Identity, error) {
	f.audience = audience
	if f.err != nil {
		return Identity{}, f.err
	}
	user, ok := f.tokens[token]
	if !ok {
		return Identity{}, fmt.Errorf("%w: token unknown", ErrUnauthenticated)
	}
	return Identity{Username: user}, nil
}

func serve(t *testing.T, rev Reviewer, header string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	var seen string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := FromContext(r.Context())
		if !ok {
			t.Fatal("the handler ran without an identity in its context")
		}
		seen = id.Username
		w.WriteHeader(http.StatusNoContent)
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := Require(rev, []string{loopdatabases}, logger)(next)
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/tenants/tn-1/plan-limits", nil)
	if header != "" {
		req.Header.Set("Authorization", header)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, seen
}

// An allowed service account gets through, with its identity in the request context, and the
// token is reviewed for the API's own audience.
func TestRequireLetsAnAllowedServiceAccountThrough(t *testing.T) {
	rev := &fakeReviewer{tokens: map[string]string{"good": loopdatabases}}
	rec, seen := serve(t, rev, "Bearer good")
	if rec.Code != http.StatusNoContent || seen != loopdatabases {
		t.Fatalf("status %d, identity %q; want 204 as %s", rec.Code, seen, loopdatabases)
	}
	if rev.audience != Audience {
		t.Errorf("reviewed for audience %q, want %q", rev.audience, Audience)
	}
}

// No token, a token that is not a bearer, and a token the cluster does not authenticate get
// 401; the handler never runs.
func TestRequireRefusesAnUnauthenticatedCaller(t *testing.T) {
	rev := &fakeReviewer{tokens: map[string]string{"good": loopdatabases}}
	for _, header := range []string{"", "Basic Z29vZA==", "Bearer ", "Bearer forged"} {
		rec, seen := serve(t, rev, header)
		if rec.Code != http.StatusUnauthorized || seen != "" {
			t.Errorf("Authorization %q: status %d, handler ran as %q; want 401", header, rec.Code, seen)
		}
	}
}

// A service account the cluster authenticates but the route does not allow gets 403.
func TestRequireRefusesAServiceAccountOutsideTheAllowlist(t *testing.T) {
	rev := &fakeReviewer{tokens: map[string]string{"other": "system:serviceaccount:loop-runtime-data-plane:looptrace"}}
	rec, seen := serve(t, rev, "Bearer other")
	if rec.Code != http.StatusForbidden || seen != "" {
		t.Fatalf("status %d, handler ran as %q; want 403", rec.Code, seen)
	}
}

// When the cluster cannot be asked, the caller gets 503, not 401: its token may be valid, and
// it must keep what it knew instead of acting as if it had been refused.
func TestRequireAnswers503WhenTheReviewCannotRun(t *testing.T) {
	rev := &fakeReviewer{err: errors.New("connection refused")}
	rec, seen := serve(t, rev, "Bearer good")
	if rec.Code != http.StatusServiceUnavailable || seen != "" {
		t.Fatalf("status %d, handler ran as %q; want 503", rec.Code, seen)
	}
}

// An empty allowlist admits nobody.
func TestRequireWithNoAllowedAccountAdmitsNobody(t *testing.T) {
	rev := &fakeReviewer{tokens: map[string]string{"good": loopdatabases}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := Require(rev, nil, logger)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Fatal("the handler ran")
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer good")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403", rec.Code)
	}
}

// tokenReviews answers TokenReview creates the way the API server does: authenticated only
// for the token it knows, and only for the audiences it was issued for.
func tokenReviews(token, user string, audiences []string) *fake.Clientset {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authnv1.TokenReview)
		out := review.DeepCopy()
		if review.Spec.Token != token {
			out.Status = authnv1.TokenReviewStatus{Error: "invalid bearer token"}
			return true, out, nil
		}
		var matched []string
		for _, want := range review.Spec.Audiences {
			for _, has := range audiences {
				if want == has {
					matched = append(matched, want)
				}
			}
		}
		if len(matched) == 0 {
			out.Status = authnv1.TokenReviewStatus{Error: "token audiences do not match"}
			return true, out, nil
		}
		out.Status = authnv1.TokenReviewStatus{Authenticated: true, Audiences: matched, User: authnv1.UserInfo{Username: user}}
		return true, out, nil
	})
	return cs
}

// The TokenReview reviewer returns the token's service account when the cluster authenticates
// it for the audience asked for.
func TestTokenReviewerReturnsTheServiceAccount(t *testing.T) {
	cs := tokenReviews("good", loopdatabases, []string{Audience})
	id, err := TokenReviewer{Reviews: cs.AuthenticationV1().TokenReviews()}.Review(context.Background(), "good", Audience)
	if err != nil || id.Username != loopdatabases {
		t.Fatalf("Review = %+v, %v; want %s", id, err, loopdatabases)
	}
}

// A token issued for another audience (the cluster's own API, say) or not authenticated at
// all is ErrUnauthenticated.
func TestTokenReviewerRefusesATokenOfAnotherAudience(t *testing.T) {
	for name, cs := range map[string]*fake.Clientset{
		"another audience": tokenReviews("good", loopdatabases, []string{"https://kubernetes.default.svc"}),
		"unknown token":    tokenReviews("other", loopdatabases, []string{Audience}),
	} {
		_, err := TokenReviewer{Reviews: cs.AuthenticationV1().TokenReviews()}.Review(context.Background(), "good", Audience)
		if !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%s: err = %v, want ErrUnauthenticated", name, err)
		}
	}
}

// A review the API server cannot run is an error, and not ErrUnauthenticated.
func TestTokenReviewerReportsAFailedReview(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "tokenreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the server is currently unable to handle the request")
	})
	_, err := TokenReviewer{Reviews: cs.AuthenticationV1().TokenReviews()}.Review(context.Background(), "good", Audience)
	if err == nil || errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("err = %v, want a failed review that is not ErrUnauthenticated", err)
	}
}
