// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package buildshttp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"

	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// AppSBOMSummary is one entry in the /builds/:id/sbom response array.
type AppSBOMSummary struct {
	AppName string `json:"app_name"`
	// Status is ready, pending while the SBOM is made after the build completed, or failed.
	Status string `json:"sbom_status"`
	// Failure says why a failed SBOM is not there.
	Failure        string `json:"sbom_failure,omitempty"`
	SBOMFormat     string `json:"sbom_format,omitempty"`
	ComponentCount int    `json:"component_count,omitempty"`
	GeneratedAt    string `json:"generated_at,omitempty"`
	// DownloadPath is the path of this API that serves the file. It is absent
	// when this boot has no object store to read it from.
	DownloadPath string `json:"download_path,omitempty"`
}

// BuildSBOMResponse is the JSON shape of GET /api/v1/builds/{id}/sbom.
//
// Stability contract per Rule 5: field names are stable; new fields can
// be appended but never renamed/removed without a major version bump.
type BuildSBOMResponse struct {
	BuildID string           `json:"build_id"`
	Apps    []AppSBOMSummary `json:"apps"`
}

// AppSBOMInfo mirrors store.AppAttestationInfo without coupling routes to db.
type AppSBOMInfo struct {
	AppName            string
	SBOMS3Key          string
	SBOMFormat         string
	SBOMComponentCount int
	SBOMGeneratedAt    string
	Signed             bool
	// Status is the row's sbom_status (ready, pending or failed), Failure its reason.
	Status  string
	Failure string
}

// AppSBOMStore is the contract for reading per-app SBOM metadata.
// Implementations: db.PostgresAppAttestationStore.
type AppSBOMStore interface {
	GetBuildAppSBOMs(ctx context.Context, tenantID, buildID string) ([]AppSBOMInfo, error)
}

// SBOMObjectReader opens a stored SBOM. The API streams the file itself: a
// presigned URL carries the storage endpoint, which a browser cannot always
// reach (getloopscale/loop-runtime#104).
type SBOMObjectReader interface {
	Open(ctx context.Context, bucket, key string) (io.ReadCloser, error)
}

// BuildSBOMHandler serves GET /api/v1/builds/:id/sbom.
//
// Sprint 6 / T1.2 — exposes per-app SBOM metadata + presigned download
// URLs. The SBOM blob itself lives in S3 (bucket: loop-runtime-static-assets);
// the DB only stores the key + counts.
type BuildSBOMHandler struct {
	store      AppSBOMStore
	objects    SBOMObjectReader
	bucketName string
	logger     *slog.Logger
}

// NewBuildSBOMHandler wires the handler. urlSigner may be nil (no S3
// configured); in that case download_path is omitted from the response.
func NewBuildSBOMHandler(
	store AppSBOMStore,
	objects SBOMObjectReader,
	bucketName string,
	logger *slog.Logger,
) *BuildSBOMHandler {
	return &BuildSBOMHandler{
		store:      store,
		objects:    objects,
		bucketName: bucketName,
		logger:     logger,
	}
}

// Get returns SBOM metadata + presigned URLs for all apps in the build.
//
// Tenant isolation: the tenant ID is read from middleware (request claims).
// Cross-tenant queries return 404 (no existence leak per ADR-0014).
//
// Each app of the build is listed with the status of its SBOM, and a ready one with its
// download path. A build with no release app row returns 404, not an empty array, as
// /attestation does.
func (h *BuildSBOMHandler) Get(w http.ResponseWriter, r *http.Request) {
	buildID := chi.URLParam(r, "id")
	if buildID == "" {
		http.Error(w, `{"error":"build_id is required"}`, http.StatusBadRequest)
		return
	}

	uc := auth.GetUserContext(r.Context())
	if uc == nil || uc.TenantID == "" {
		http.Error(w, `{"error":"unauthenticated"}`, http.StatusUnauthorized)
		return
	}
	tenantID := uc.TenantID

	infos, err := h.store.GetBuildAppSBOMs(r.Context(), tenantID, buildID)
	if err != nil {
		if errors.Is(err, loopruntimeerrors.ErrBuildNotFound) {
			http.Error(w, `{"error":"build not found"}`, http.StatusNotFound)
			return
		}
		h.logger.Error("sbom lookup failed",
			"build_id", buildID,
			"tenant_id", tenantID,
			"error", err,
		)
		http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
		return
	}

	var apps []AppSBOMSummary
	for _, in := range infos {
		summary := AppSBOMSummary{AppName: in.AppName, Status: in.Status, Failure: in.Failure}
		if in.SBOMS3Key == "" {
			apps = append(apps, summary)
			continue
		}
		summary.SBOMFormat = in.SBOMFormat
		summary.ComponentCount = in.SBOMComponentCount
		summary.GeneratedAt = in.SBOMGeneratedAt
		if h.canServeFiles() {
			summary.DownloadPath = "/api/v1/builds/" + url.PathEscape(buildID) + "/sbom/" + url.PathEscape(in.AppName) + "/download"
		}
		apps = append(apps, summary)
	}

	if len(apps) == 0 {
		http.Error(w, `{"error":"this build has no release app"}`, http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(BuildSBOMResponse{
		BuildID: buildID,
		Apps:    apps,
	})
}

func (h *BuildSBOMHandler) canServeFiles() bool {
	return h.objects != nil && h.bucketName != ""
}

// Download handles GET /api/v1/builds/{id}/sbom/{app}/download: the SBOM file
// of one app of the build, as an attachment.
func (h *BuildSBOMHandler) Download(w http.ResponseWriter, r *http.Request) {
	buildID := chi.URLParam(r, "id")
	appName := chi.URLParam(r, "app")
	if buildID == "" || appName == "" {
		http.Error(w, `{"error":"build_id and app are required"}`, http.StatusBadRequest)
		return
	}
	uc := auth.GetUserContext(r.Context())
	if uc == nil || uc.TenantID == "" {
		http.Error(w, `{"error":"unauthenticated"}`, http.StatusUnauthorized)
		return
	}

	// The lookup is by tenant, so the key that is opened below always belongs
	// to the caller: no key comes from the request.
	infos, err := h.store.GetBuildAppSBOMs(r.Context(), uc.TenantID, buildID)
	if err != nil {
		if errors.Is(err, loopruntimeerrors.ErrBuildNotFound) {
			http.Error(w, `{"error":"build not found"}`, http.StatusNotFound)
			return
		}
		h.logger.Error("sbom lookup failed", "build_id", buildID, "tenant_id", uc.TenantID, "error", err)
		http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
		return
	}
	var app *AppSBOMInfo
	for i := range infos {
		if infos[i].AppName == appName {
			app = &infos[i]
		}
	}
	switch {
	case app == nil:
		http.Error(w, `{"error":"this build has no such app"}`, http.StatusNotFound)
		return
	case app.SBOMS3Key == "" && app.Status == sbomPending:
		writeSBOMRefusal(w, http.StatusConflict, "the SBOM of this app is still being made; try again in a minute", app)
		return
	case app.SBOMS3Key == "":
		writeSBOMRefusal(w, http.StatusNotFound, "this app has no SBOM: "+app.Failure, app)
		return
	case !h.canServeFiles():
		http.Error(w, `{"error":"no SBOM available for this app"}`, http.StatusNotFound)
		return
	}
	key := app.SBOMS3Key

	body, err := h.objects.Open(r.Context(), h.bucketName, key)
	if err != nil {
		h.logger.Error("sbom object could not be opened", "build_id", buildID, "app", appName, "error", err)
		http.Error(w, `{"error":"the SBOM could not be read from storage"}`, http.StatusBadGateway)
		return
	}
	defer func() { _ = body.Close() }()

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{
		"filename": buildID + "-" + appName + ".cdx.json",
	}))
	if _, err := io.Copy(w, body); err != nil {
		h.logger.Warn("sbom download interrupted", "build_id", buildID, "app", appName, "error", err)
	}
}

const sbomPending = "pending"

// writeSBOMRefusal answers a download of an SBOM that is not there with the reason and the
// app's SBOM status.
func writeSBOMRefusal(w http.ResponseWriter, code int, reason string, app *AppSBOMInfo) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": reason, "sbom_status": app.Status})
}
