// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package artifactshttp

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/artifacts"
)

type artifactBody struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`
	Visibility string   `json:"visibility"`
	Version    int      `json:"version"`
	SizeBytes  int64    `json:"size_bytes"`
	FileCount  int      `json:"file_count"`
	Invites    []string `json:"invites"`
	URL        string   `json:"url"`
}

type viewBody struct {
	ContentURL string       `json:"content_url"`
	ExpiresAt  string       `json:"expires_at"`
	Artifact   artifactBody `json:"artifact"`
}

func decode[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return v
}

func (h *harness) publish(t *testing.T, as user, title string, files ...file) artifactBody {
	t.Helper()
	body, ct := multipartFiles(t, title, files...)
	rec := h.do(t, &as, http.MethodPost, "/api/v1/artifacts", body, ct)
	if rec.Code != http.StatusCreated {
		t.Fatalf("publish: status %d, body %s", rec.Code, rec.Body)
	}
	return decode[artifactBody](t, rec.Body.Bytes())
}

func TestPublishingStoresEveryFileAndStartsPrivate(t *testing.T) {
	h := newHarness(t)
	got := h.publish(t, ana, "Q4 sales", file{"index.html", "<h1>Q4</h1>"}, file{"data/sales.csv", "a,b\n1,2\n"})

	if !strings.HasPrefix(got.ID, "art-") || got.Version != 1 || got.Visibility != "private" || got.Title != "Q4 sales" {
		t.Errorf("published artifact = %+v, want a private art- artifact at version 1 titled Q4 sales", got)
	}
	if got.FileCount != 2 || got.SizeBytes != int64(len("<h1>Q4</h1>")+len("a,b\n1,2\n")) {
		t.Errorf("file_count=%d size_bytes=%d, want the two files and their bytes", got.FileCount, got.SizeBytes)
	}
	want := []string{
		testBucket + "/artifacts/acme/" + got.ID + "/v1/data/sales.csv",
		testBucket + "/artifacts/acme/" + got.ID + "/v1/index.html",
	}
	if keys := h.blobs.keys(); strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Errorf("stored objects %v, want %v", keys, want)
	}
}

func TestPublishingRefusesABundleWithoutAnIndexPage(t *testing.T) {
	h := newHarness(t)
	body, ct := multipartFiles(t, "x", file{"data.csv", "1"})
	if rec := h.do(t, &ana, http.MethodPost, "/api/v1/artifacts", body, ct); rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400; body %s", rec.Code, rec.Body)
	}
	if keys := h.blobs.keys(); len(keys) != 0 {
		t.Errorf("a refused bundle left objects behind: %v", keys)
	}
}

func TestPublishingRefusesAPathThatLeavesTheArtifact(t *testing.T) {
	h := newHarness(t)
	body, ct := multipartFiles(t, "x", file{"index.html", "1"}, file{"../other/index.html", "2"})
	if rec := h.do(t, &ana, http.MethodPost, "/api/v1/artifacts", body, ct); rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400; body %s", rec.Code, rec.Body)
	}
}

func TestPublishingRefusesMoreThanSixteenMebibytes(t *testing.T) {
	h := newHarness(t)
	big := strings.Repeat("x", artifacts.MaxBundleBytes)
	body, ct := multipartFiles(t, "x", file{"index.html", "1"}, file{"big.bin", big})
	if rec := h.do(t, &ana, http.MethodPost, "/api/v1/artifacts", body, ct); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413; body %.200s", rec.Code, rec.Body)
	}
	if keys := h.blobs.keys(); len(keys) != 0 {
		t.Errorf("a refused bundle left objects behind: %v", keys)
	}
}

func TestPublishingNeedsATitle(t *testing.T) {
	h := newHarness(t)
	body, ct := multipartFiles(t, "", file{"index.html", "1"})
	if rec := h.do(t, &ana, http.MethodPost, "/api/v1/artifacts", body, ct); rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400; body %s", rec.Code, rec.Body)
	}
}

func TestOnlyTheAuthorManagesAArtifact(t *testing.T) {
	h := newHarness(t)
	r := h.publish(t, ana, "Q4", file{"index.html", "1"})

	for _, req := range []struct{ method, target, body string }{
		{http.MethodGet, "/api/v1/artifacts/" + r.ID, ""},
		{http.MethodPatch, "/api/v1/artifacts/" + r.ID, `{"visibility":"public"}`},
		{http.MethodDelete, "/api/v1/artifacts/" + r.ID, ""},
	} {
		for _, other := range []user{bia, caio} {
			rec := h.do(t, &other, req.method, req.target, strings.NewReader(req.body), "application/json")
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s %s as %s: status %d, want 404", req.method, req.target, other.id, rec.Code)
			}
		}
	}
	list := decode[struct {
		Artifacts []artifactBody `json:"artifacts"`
	}](t, h.do(t, &bia, http.MethodGet, "/api/v1/artifacts", nil, "").Body.Bytes())
	if len(list.Artifacts) != 0 {
		t.Errorf("a teammate's list shows %d artifacts of the author", len(list.Artifacts))
	}
	if got, _ := h.store.Get(nil, "acme", r.ID); got.Visibility != artifacts.VisibilityPrivate {
		t.Errorf("a teammate changed the visibility to %s", got.Visibility)
	}
}

func TestTheAuthorListsAndUpdatesTheirArtifacts(t *testing.T) {
	h := newHarness(t)
	r := h.publish(t, ana, "Q4", file{"index.html", "1"})

	rec := h.do(t, &ana, http.MethodPatch, "/api/v1/artifacts/"+r.ID,
		strings.NewReader(`{"title":"Q4 final","visibility":"invited","invites":["Caio@Globex.dev"]}`), "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: status %d, body %s", rec.Code, rec.Body)
	}
	got := decode[artifactBody](t, rec.Body.Bytes())
	if got.Title != "Q4 final" || got.Visibility != "invited" || strings.Join(got.Invites, ",") != "caio@globex.dev" {
		t.Errorf("after patch: %+v", got)
	}
	list := decode[struct {
		Artifacts []artifactBody `json:"artifacts"`
	}](t, h.do(t, &ana, http.MethodGet, "/api/v1/artifacts", nil, "").Body.Bytes())
	if len(list.Artifacts) != 1 || list.Artifacts[0].ID != r.ID {
		t.Errorf("the author's list = %+v, want the one artifact", list.Artifacts)
	}
	if want := "/r/" + r.ID; list.Artifacts[0].URL != want {
		t.Errorf("url = %q, want %q", list.Artifacts[0].URL, want)
	}
}

func TestUpdateRefusesAnUnknownVisibilityAndABadEmail(t *testing.T) {
	h := newHarness(t)
	r := h.publish(t, ana, "Q4", file{"index.html", "1"})
	for _, body := range []string{`{"visibility":"team"}`, `{"invites":["not-an-email"]}`, `{"title":""}`, `{`} {
		rec := h.do(t, &ana, http.MethodPatch, "/api/v1/artifacts/"+r.ID, strings.NewReader(body), "application/json")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("patch %s: status %d, want 400", body, rec.Code)
		}
	}
}

func TestANewVersionReplacesTheContentAndDropsTheOldFiles(t *testing.T) {
	h := newHarness(t)
	r := h.publish(t, ana, "Q4", file{"index.html", "v1"}, file{"old.csv", "1"})

	body, ct := multipartFiles(t, "", file{"index.html", "v2"})
	rec := h.do(t, &ana, http.MethodPost, "/api/v1/artifacts/"+r.ID+"/versions", body, ct)
	if rec.Code != http.StatusOK {
		t.Fatalf("publish v2: status %d, body %s", rec.Code, rec.Body)
	}
	if got := decode[artifactBody](t, rec.Body.Bytes()); got.Version != 2 || got.FileCount != 1 {
		t.Errorf("after the new version: %+v, want version 2 with one file", got)
	}
	want := testBucket + "/artifacts/acme/" + r.ID + "/v2/index.html"
	if keys := h.blobs.keys(); len(keys) != 1 || keys[0] != want {
		t.Errorf("stored objects %v, want only %s", keys, want)
	}

	body, ct = multipartFiles(t, "", file{"index.html", "v3"})
	if rec := h.do(t, &bia, http.MethodPost, "/api/v1/artifacts/"+r.ID+"/versions", body, ct); rec.Code != http.StatusNotFound {
		t.Errorf("a teammate published a version: status %d, want 404", rec.Code)
	}
}

func TestDeletingAArtifactRemovesItsFiles(t *testing.T) {
	h := newHarness(t)
	r := h.publish(t, ana, "Q4", file{"index.html", "1"})
	if rec := h.do(t, &ana, http.MethodDelete, "/api/v1/artifacts/"+r.ID, nil, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: status %d, body %s", rec.Code, rec.Body)
	}
	if keys := h.blobs.keys(); len(keys) != 0 {
		t.Errorf("objects left after delete: %v", keys)
	}
	if rec := h.do(t, &ana, http.MethodGet, "/api/v1/artifacts/"+r.ID, nil, ""); rec.Code != http.StatusNotFound {
		t.Errorf("get after delete: status %d, want 404", rec.Code)
	}
}

func (h *harness) view(t *testing.T, as *user, id string) (int, viewBody) {
	t.Helper()
	target := "/api/v1/artifacts/" + id + "/view"
	if as == nil {
		target = "/api/v1/public/artifacts/" + id + "/view"
	}
	rec := h.do(t, as, http.MethodGet, target, nil, "")
	if rec.Code != http.StatusOK {
		return rec.Code, viewBody{}
	}
	return rec.Code, decode[viewBody](t, rec.Body.Bytes())
}

func (h *harness) share(t *testing.T, id, body string) {
	t.Helper()
	if rec := h.do(t, &ana, http.MethodPatch, "/api/v1/artifacts/"+id, strings.NewReader(body), "application/json"); rec.Code != http.StatusOK {
		t.Fatalf("share %s: status %d, body %s", body, rec.Code, rec.Body)
	}
}

func TestViewHandsTheAuthorAShortLivedContentURL(t *testing.T) {
	h := newHarness(t)
	r := h.publish(t, ana, "Q4", file{"index.html", "1"})

	code, v := h.view(t, &ana, r.ID)
	if code != http.StatusOK {
		t.Fatalf("the author's view: status %d", code)
	}
	u, err := url.Parse(v.ContentURL)
	if err != nil || u.Scheme != "https" || u.Host != testContentHost || !strings.HasPrefix(u.Path, "/c/") || !strings.HasSuffix(u.Path, "/") {
		t.Errorf("content_url = %q, want https://%s/c/<token>/", v.ContentURL, testContentHost)
	}
	expires, err := time.Parse(time.RFC3339, v.ExpiresAt)
	if err != nil || !expires.After(testNow) || expires.Sub(testNow) > time.Hour {
		t.Errorf("expires_at = %q, want within the hour after %s", v.ExpiresAt, testNow)
	}
	if v.Artifact.Title != "Q4" {
		t.Errorf("view artifact = %+v", v.Artifact)
	}
}

func TestViewFollowsTheVisibility(t *testing.T) {
	h := newHarness(t)
	r := h.publish(t, ana, "Q4", file{"index.html", "1"})

	// Private: the author alone.
	for name, as := range map[string]*user{"teammate": &bia, "other tenant": &caio, "anonymous": nil} {
		if code, _ := h.view(t, as, r.ID); code != http.StatusNotFound {
			t.Errorf("private artifact, %s: status %d, want 404", name, code)
		}
	}

	h.share(t, r.ID, `{"visibility":"invited","invites":["caio@globex.dev"]}`)
	if code, _ := h.view(t, &caio, r.ID); code != http.StatusOK {
		t.Errorf("invited artifact, invited user in another tenant: status %d, want 200", code)
	}
	for name, as := range map[string]*user{"teammate not invited": &bia, "anonymous": nil} {
		if code, _ := h.view(t, as, r.ID); code != http.StatusNotFound {
			t.Errorf("invited artifact, %s: status %d, want 404", name, code)
		}
	}

	h.share(t, r.ID, `{"visibility":"public"}`)
	for name, as := range map[string]*user{"teammate": &bia, "anonymous": nil} {
		if code, _ := h.view(t, as, r.ID); code != http.StatusOK {
			t.Errorf("public artifact, %s: status %d, want 200", name, code)
		}
	}

	h.share(t, r.ID, `{"visibility":"private"}`)
	if code, _ := h.view(t, &caio, r.ID); code != http.StatusNotFound {
		t.Errorf("back to private, the once-invited user: status %d, want 404", code)
	}
	if code, _ := h.view(t, nil, "art-ffffffffffffffff"); code != http.StatusNotFound {
		t.Errorf("unknown artifact: status %d, want 404", code)
	}
}

func TestViewDoesNotShowTheAuthorEmailToAnonymousVisitors(t *testing.T) {
	h := newHarness(t)
	r := h.publish(t, ana, "Q4", file{"index.html", "1"})
	h.share(t, r.ID, `{"visibility":"public"}`)
	rec := h.do(t, nil, http.MethodGet, "/api/v1/public/artifacts/"+r.ID+"/view", nil, "")
	if strings.Contains(rec.Body.String(), ana.email) {
		t.Errorf("the public view leaks the author's email: %s", rec.Body)
	}
}
