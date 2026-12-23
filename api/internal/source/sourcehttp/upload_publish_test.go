// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcehttp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/archive"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// What an upload leaves behind: one canonical archive in object storage under
// its digest, recorded under the id the client deploys, and nothing at all when
// the bundle is refused.

// memoryObjects is object storage in memory.
type memoryObjects struct {
	mu      sync.Mutex
	objects map[string][]byte // "bucket/key"
	err     error
}

func newMemoryObjects() *memoryObjects { return &memoryObjects{objects: map[string][]byte{}} }

func (m *memoryObjects) Upload(_ context.Context, bucket, key string, data io.Reader) error {
	if m.err != nil {
		return m.err
	}
	b, err := io.ReadAll(data)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[bucket+"/"+key] = b
	return nil
}

// memoryArchives is the source registry in memory.
type memoryArchives struct {
	mu      sync.Mutex
	records map[string]sourcearchive.Record // "tenant/ref"
	err     error
}

func newMemoryArchives() *memoryArchives {
	return &memoryArchives{records: map[string]sourcearchive.Record{}}
}

func (x *memoryArchives) Publish(ctx context.Context, tenantID, ref string, rec sourcearchive.Record, store func(context.Context, string) error) error {
	// A fake stores every archive under one object id.
	rec.ObjectID = "00000000-0000-4000-8000-000000000001"
	if err := store(ctx, sourcearchive.ObjectKey(tenantID, rec.Digest, rec.ObjectID)); err != nil {
		return err
	}
	return x.recordArchive(ctx, tenantID, ref, rec)
}

func (m *memoryArchives) recordArchive(_ context.Context, tenantID, ref string, rec sourcearchive.Record) error {
	if m.err != nil {
		return m.err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records[tenantID+"/"+ref] = rec
	return nil
}

func (m *memoryArchives) Lookup(_ context.Context, tenantID, ref string) (sourcearchive.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[tenantID+"/"+ref]
	if !ok {
		return sourcearchive.Record{}, sourcearchive.ErrNotRecorded
	}
	return rec, nil
}

type tarEntry struct {
	name, body, linkname string
	typeflag             byte
}

// sourceTarGz is a tar.gz of the given entries, as the CLI sends it.
func sourceTarGz(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Mode: 0o644, Typeflag: e.typeflag, Linkname: e.linkname}
		if hdr.Typeflag == 0 {
			hdr.Typeflag = tar.TypeReg
			hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func projectTarGz(t *testing.T) []byte {
	t.Helper()
	return sourceTarGz(t, tarEntry{name: "server.js", body: "require('http').createServer().listen(3000)\n"})
}

const validServicesJSON = `{"version":2,"project":"my-api","services":[{` +
	`"name":"web","runtime":"node","port":3000,` +
	`"proxy":"/api","dev":"npm run dev","start":"node server.js",` +
	`"healthcheck":"/health","cors":false,"passSetCookie":false}]}`

// uploadRequest is an authenticated upload of the given bundle bytes.
func uploadRequest(t *testing.T, servicesJSON string, bundle []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	if err := w.WriteField("services_json", servicesJSON); err != nil {
		t.Fatal(err)
	}
	part, err := w.CreateFormFile("bundle", "bundle.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(bundle); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/source/upload", &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return routestest.WithAuth(req, routestest.DefaultUserContext())
}

func upload(t *testing.T, h *SourceHandler, bundle []byte) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.Upload(rec, uploadRequest(t, validServicesJSON, bundle))
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body
}

func TestUploadStoresTheCanonicalArchiveAndRecordsTheIdItAnswers(t *testing.T) {
	objects, archives := newMemoryObjects(), newMemoryArchives()
	h := NewSourceHandler(objects, archives, WithSourceBucket("bkt"))

	code, body := upload(t, h, projectTarGz(t))
	if code != http.StatusOK {
		t.Fatalf("status %d: %v", code, body)
	}
	digest, _ := body["source_digest"].(string)
	if !sourcearchive.ValidDigest(digest) || body["commit_sha"] != sourcearchive.UploadRef(digest) {
		t.Fatalf("answer %v: want commit_sha ch-<digest> and a SHA-256 source_digest", body)
	}

	tenant := routestest.DefaultUserContext().TenantID
	stored, ok := objects.objects["bkt/"+sourcearchive.ObjectKey(tenant, digest, "00000000-0000-4000-8000-000000000001")]
	if !ok {
		t.Fatalf("no object under %s; objects: %d", sourcearchive.ObjectKey(tenant, digest, "00000000-0000-4000-8000-000000000001"), len(objects.objects))
	}
	sum := sha256.Sum256(stored)
	if hex.EncodeToString(sum[:]) != digest || float64(len(stored)) != body["source_size"] {
		t.Fatalf("stored object is not the archive the answer names")
	}
	rec, err := archives.Lookup(context.Background(), tenant, sourcearchive.UploadRef(digest))
	if err != nil || rec.Digest != digest || rec.Size != int64(len(stored)) || rec.Origin != sourcearchive.OriginUpload {
		t.Fatalf("recorded %+v, %v", rec, err)
	}
	if apps, _ := body["apps"].([]any); len(apps) != 1 || apps[0] != "web" {
		t.Fatalf("apps = %v, want [web]", body["apps"])
	}
}

func TestUploadOfTheSameTreeAnswersTheSameId(t *testing.T) {
	h := NewSourceHandler(newMemoryObjects(), newMemoryArchives())
	tree := []tarEntry{{name: "a.js", body: "a"}, {name: "b/c.js", body: "c"}}
	reordered := []tarEntry{{name: "b/c.js", body: "c"}, {name: "a.js", body: "a"}}

	_, first := upload(t, h, sourceTarGz(t, tree...))
	_, second := upload(t, h, sourceTarGz(t, reordered...))
	if first["commit_sha"] == nil || first["commit_sha"] != second["commit_sha"] {
		t.Fatalf("the same tree answered %v and %v", first["commit_sha"], second["commit_sha"])
	}
}

// A bundle the build could not use safely is refused before anything is
// stored: a Git bundle (the platform no longer runs Git), corrupt bytes, links,
// paths that leave the project, and a tree with no file.
func TestUploadRefusesABundleThatIsNotASafeSourceArchive(t *testing.T) {
	cases := map[string][]byte{
		"git bundle":  []byte("# v2 git bundle\n0123456789abcdef0123456789abcdef01234567 refs/heads/main\n"),
		"corrupt":     projectTarGz(t)[:20],
		"parent path": sourceTarGz(t, tarEntry{name: "../escape.js", body: "x"}),
		"symlink":     sourceTarGz(t, tarEntry{name: "key", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"}),
		"no file":     sourceTarGz(t),
		"bad trailer": badGzipChecksum(projectTarGz(t)),
		"cut trailer": func() []byte { b := projectTarGz(t); return b[:len(b)-4] }(),
		"fifo":        sourceTarGz(t, tarEntry{name: "pipe", typeflag: tar.TypeFifo}),
	}
	for name, bundle := range cases {
		t.Run(name, func(t *testing.T) {
			objects, archives := newMemoryObjects(), newMemoryArchives()
			code, body := upload(t, NewSourceHandler(objects, archives), bundle)
			if code != http.StatusBadRequest || body["code"] != "SOURCE_ARCHIVE_REJECTED" {
				t.Fatalf("want 400 SOURCE_ARCHIVE_REJECTED, got %d %v", code, body)
			}
			if msg, _ := body["message"].(string); !strings.Contains(msg, "gzip-compressed tar") {
				t.Fatalf("message %q does not say what the platform accepts", msg)
			}
			if len(objects.objects) != 0 || len(archives.records) != 0 {
				t.Fatalf("a refused bundle left %d objects and %d records", len(objects.objects), len(archives.records))
			}
		})
	}
}

// badGzipChecksum flips a bit of the CRC-32 in the gzip trailer: every tar
// entry still reads, only the end of the stream tells the bytes apart.
func badGzipChecksum(b []byte) []byte {
	b[len(b)-8] ^= 0xff
	return b
}

// What an archive may expand to is bounded on every path; the upload refuses
// one past the bound it was given before anything is stored.
func TestUploadRefusesAnArchivePastTheTreeLimits(t *testing.T) {
	objects, archives := newMemoryObjects(), newMemoryArchives()
	h := NewSourceHandler(objects, archives, WithTreeLimits(archive.Limits{Entries: 1}))

	code, body := upload(t, h, sourceTarGz(t, tarEntry{name: "a.js", body: "a"}, tarEntry{name: "b.js", body: "b"}))

	if code != http.StatusBadRequest || body["code"] != "SOURCE_ARCHIVE_REJECTED" {
		t.Fatalf("want 400 SOURCE_ARCHIVE_REJECTED, got %d %v", code, body)
	}
	if len(objects.objects) != 0 || len(archives.records) != 0 {
		t.Fatalf("a refused bundle left %d objects and %d records", len(objects.objects), len(archives.records))
	}
}

func TestUploadAnswersSourceUploadFailedWhenThePlatformFails(t *testing.T) {
	t.Run("object storage", func(t *testing.T) {
		objects, archives := newMemoryObjects(), newMemoryArchives()
		objects.err = errors.New("503 slow down")
		code, body := upload(t, NewSourceHandler(objects, archives), projectTarGz(t))
		if code != http.StatusInternalServerError || body["code"] != "SOURCE_UPLOAD_FAILED" {
			t.Fatalf("want 500 SOURCE_UPLOAD_FAILED, got %d %v", code, body)
		}
		// The client is answered no id to deploy, and nothing resolves: the
		// registry makes a reference resolvable only after its object is stored
		// (the PostgreSQL store proves that order in tests/integration).
		if _, answered := body["commit_sha"]; answered {
			t.Fatalf("a failed upload answered a source id: %v", body)
		}
		if len(archives.records) != 0 {
			t.Fatalf("a failed upload left %d resolvable references", len(archives.records))
		}
	})
	t.Run("registry", func(t *testing.T) {
		archives := newMemoryArchives()
		archives.err = errors.New("connection reset")
		code, body := upload(t, NewSourceHandler(newMemoryObjects(), archives), projectTarGz(t))
		if code != http.StatusInternalServerError || body["code"] != "SOURCE_UPLOAD_FAILED" {
			t.Fatalf("want 500 SOURCE_UPLOAD_FAILED, got %d %v", code, body)
		}
	})
}
