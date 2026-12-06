// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package artifactshttp

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/artifacts"
	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
)

// memoryArtifacts is one in-memory table behind both the tenant store and the
// cross-tenant finder, as the database is.
type memoryArtifacts struct {
	mu   sync.Mutex
	rows map[string]artifacts.Artifact
}

func newMemoryArtifacts() *memoryArtifacts {
	return &memoryArtifacts{rows: map[string]artifacts.Artifact{}}
}

func (m *memoryArtifacts) Create(_ context.Context, r artifacts.Artifact) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows[r.ID] = r
	return nil
}

func (m *memoryArtifacts) Get(_ context.Context, tenantID, id string) (artifacts.Artifact, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[id]
	if !ok || r.TenantID != tenantID {
		return artifacts.Artifact{}, artifacts.ErrNotFound
	}
	return r, nil
}

func (m *memoryArtifacts) ListByAuthor(_ context.Context, tenantID, authorID string) ([]artifacts.Artifact, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []artifacts.Artifact
	for _, r := range m.rows {
		if r.TenantID == tenantID && r.AuthorID == authorID {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *memoryArtifacts) SetVersion(_ context.Context, tenantID, id string, from, to int, size int64, files int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[id]
	if !ok || r.TenantID != tenantID {
		return artifacts.ErrNotFound
	}
	if r.Version != from {
		return artifacts.ErrVersionMoved
	}
	r.Version, r.SizeBytes, r.FileCount = to, size, files
	m.rows[id] = r
	return nil
}

func (m *memoryArtifacts) Update(_ context.Context, tenantID, id, title string, v artifacts.Visibility) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[id]
	if !ok || r.TenantID != tenantID {
		return artifacts.ErrNotFound
	}
	r.Title, r.Visibility = title, v
	m.rows[id] = r
	return nil
}

func (m *memoryArtifacts) SetInvites(_ context.Context, tenantID, id string, emails []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[id]
	if !ok || r.TenantID != tenantID {
		return artifacts.ErrNotFound
	}
	r.Invites = emails
	m.rows[id] = r
	return nil
}

func (m *memoryArtifacts) Delete(_ context.Context, tenantID, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[id]
	if !ok || r.TenantID != tenantID {
		return artifacts.ErrNotFound
	}
	delete(m.rows, id)
	return nil
}

func (m *memoryArtifacts) CountByTenant(_ context.Context, tenantID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.rows {
		if r.TenantID == tenantID {
			n++
		}
	}
	return n, nil
}

func (m *memoryArtifacts) Find(_ context.Context, id string) (artifacts.Artifact, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[id]
	if !ok {
		return artifacts.Artifact{}, artifacts.ErrNotFound
	}
	return r, nil
}

type memoryBlobs struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newMemoryBlobs() *memoryBlobs { return &memoryBlobs{objects: map[string][]byte{}} }

func (b *memoryBlobs) Upload(_ context.Context, bucket, key string, data io.Reader) error {
	content, err := io.ReadAll(data)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[bucket+"/"+key] = content
	return nil
}

func (b *memoryBlobs) Open(_ context.Context, bucket, key string) (io.ReadCloser, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	content, ok := b.objects[bucket+"/"+key]
	if !ok {
		return nil, artifacts.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(content)), nil
}

func (b *memoryBlobs) DeletePrefix(_ context.Context, bucket, prefix string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for k := range b.objects {
		if strings.HasPrefix(k, bucket+"/"+prefix) {
			delete(b.objects, k)
		}
	}
	return nil
}

func (b *memoryBlobs) keys() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for k := range b.objects {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

const (
	testBucket      = "loop-runtime-builds"
	testContentHost = "artifacts.staging.getloopscale.app"
	testConsole     = "https://app.staging.getloopscale.com"
)

var testNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

type harness struct {
	content *ContentHandler
	store   *memoryArtifacts
	blobs   *memoryBlobs
	router  chi.Router
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	store, blobs := newMemoryArtifacts(), newMemoryBlobs()
	h := NewHandler(Deps{
		Store: store, Finder: store, Blobs: blobs, Bucket: testBucket,
		ContentKey: artifacts.DeriveContentKey("test secret"), ContentHost: testContentHost,
	})
	h.now = func() time.Time { return testNow }
	content := NewContentHandler(ContentDeps{
		Blobs: blobs, Bucket: testBucket, ContentKey: artifacts.DeriveContentKey("test secret"),
		ContentHost: testContentHost, FrameAncestors: testConsole,
	})
	content.now = func() time.Time { return testNow }

	r := chi.NewRouter()
	r.Get("/api/v1/public/artifacts/{id}/view", h.PublicView)
	r.Get(ContentRoute, content.Serve)
	r.Group(func(r chi.Router) {
		r.Use(requireTestUser)
		r.Post("/api/v1/artifacts", h.Create)
		r.Get("/api/v1/artifacts", h.List)
		r.Get("/api/v1/artifacts/{id}", h.Get)
		r.Patch("/api/v1/artifacts/{id}", h.Update)
		r.Post("/api/v1/artifacts/{id}/versions", h.Publish)
		r.Delete("/api/v1/artifacts/{id}", h.Delete)
		r.Get("/api/v1/artifacts/{id}/view", h.View)
	})
	return &harness{content: content, store: store, blobs: blobs, router: r}
}

// requireTestUser reads the caller from test headers, standing in for the
// authentication middleware.
func requireTestUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uc := &auth.UserContext{
			UserID: r.Header.Get("X-Test-User"), TenantID: r.Header.Get("X-Test-Tenant"),
			Email: r.Header.Get("X-Test-Email"), Role: "member",
		}
		if uc.UserID == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.UserContextKeyPublic(), uc)))
	})
}

type user struct{ id, tenant, email string }

var (
	ana  = user{"user-ana", "acme", "ana@acme.dev"}
	bia  = user{"user-bia", "acme", "bia@acme.dev"}
	caio = user{"user-caio", "globex", "caio@globex.dev"}
)

func (h *harness) do(t *testing.T, as *user, method, target string, body io.Reader, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if as != nil {
		req.Header.Set("X-Test-User", as.id)
		req.Header.Set("X-Test-Tenant", as.tenant)
		req.Header.Set("X-Test-Email", as.email)
	}
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	return rec
}

type file struct{ path, content string }

// multipartFiles builds the upload body: one "file" part per file, the path
// in the filename parameter, as `curl -F 'file=@x;filename=data/x.csv'` sends.
func multipartFiles(t *testing.T, title string, files ...file) (io.Reader, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if title != "" {
		if err := w.WriteField("title", title); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range files {
		hdr := textproto.MIMEHeader{}
		hdr.Set("Content-Disposition", `form-data; name="file"; filename="`+f.path+`"`)
		part, err := w.CreatePart(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte(f.content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, w.FormDataContentType()
}
