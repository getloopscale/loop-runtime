// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcehttp

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	"github.com/getloopscale/loop-runtime/api/internal/source"
)

func uploadWithReservedEnvKey(t *testing.T, h *SourceHandler) *httptest.ResponseRecorder {
	t.Helper()
	servicesJSON := `{"version":2,"project":"my-api","services":[{` +
		`"name":"web","runtime":"node","port":3000,` +
		`"proxy":"/api","dev":"npm run dev","start":"node server.js",` +
		`"healthcheck":"/health","cors":false,"passSetCookie":false,` +
		`"env":{"LD_PRELOAD":"/x.so"}}]}`
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("services_json", servicesJSON)
	bundlePart, _ := w.CreateFormFile("bundle", "bundle.tar.gz")
	_, _ = bundlePart.Write(projectTarGz(t))
	_ = w.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/source/upload", &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	rec := httptest.NewRecorder()
	h.Upload(rec, routestest.WithAuth(req, routestest.DefaultUserContext()))
	return rec
}

// TestUploadEnforcesTheReservedEnvBlocklistUnlessConfiguredToWarn pins the
// handler's blocklist mode to its construction: enforcing by default whatever
// the process environment says, and warning only when the composition root
// passes EnvBlocklistWarn.
func TestUploadEnforcesTheReservedEnvBlocklistUnlessConfiguredToWarn(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_ENV_BLOCKLIST_MODE", "warn")

	t.Run("default handler refuses", func(t *testing.T) {
		objects := newMemoryObjects()

		rec := uploadWithReservedEnvKey(t, NewSourceHandler(objects, newMemoryArchives()))

		if rec.Code != http.StatusUnprocessableEntity || len(objects.objects) != 0 {
			t.Fatalf("want 422 and nothing stored, got %d with %d object(s): %s", rec.Code, len(objects.objects), rec.Body.String())
		}
	})

	t.Run("warn handler accepts", func(t *testing.T) {
		objects := newMemoryObjects()

		rec := uploadWithReservedEnvKey(t, NewSourceHandler(objects, newMemoryArchives(), WithEnvBlocklistMode(source.EnvBlocklistWarn)))

		if len(objects.objects) != 1 {
			t.Fatalf("warn mode did not store the archive, got %d: %s", rec.Code, rec.Body.String())
		}
	})
}
