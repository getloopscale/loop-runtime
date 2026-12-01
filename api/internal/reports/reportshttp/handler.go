// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors

// Package reportshttp serves shared reports: the authenticated routes that
// publish and share them, the view that hands out a short-lived content URL,
// and the content host that serves the files in a sandbox.
package reportshttp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/httpio"
	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/reports"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/id"
)

const (
	// ContentTokenTTL is how long a content URL opens the report. The console
	// asks for a new one each time the report is opened.
	ContentTokenTTL = time.Hour
	// maxTitleLength bounds a report title, in characters.
	maxTitleLength = 200
	// multipartOverhead is the room a request body gets over the files it
	// carries, for the part headers and the title.
	multipartOverhead = 1 << 20
)

// Deps are what the report routes need.
type Deps struct {
	Store  reports.Store
	Finder reports.Finder
	Blobs  reports.Blobs
	Bucket string
	// ContentKey signs content tokens (reports.DeriveContentKey).
	ContentKey []byte
	// ContentHost is the host reports are served from, such as
	// reports.staging.getloopscale.app.
	ContentHost string
}

// Handler serves the report routes under /api/v1/reports and the public view.
type Handler struct {
	deps Deps
	now  func() time.Time
}

// NewHandler builds the handler.
func NewHandler(deps Deps) *Handler {
	return &Handler{deps: deps, now: time.Now}
}

type reportResponse struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Visibility  string   `json:"visibility"`
	Version     int      `json:"version"`
	SizeBytes   int64    `json:"size_bytes"`
	FileCount   int      `json:"file_count"`
	Invites     []string `json:"invites"`
	AuthorEmail string   `json:"author_email,omitempty"`
	// URL is the console path that opens the report, the link to share.
	URL       string `json:"url"`
	CreatedAt string `json:"created_at,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

func responseOf(r reports.Report) reportResponse {
	invites := r.Invites
	if invites == nil {
		invites = []string{}
	}
	out := reportResponse{
		ID: r.ID, Title: r.Title, Visibility: string(r.Visibility), Version: r.Version,
		SizeBytes: r.SizeBytes, FileCount: r.FileCount, Invites: invites, AuthorEmail: r.AuthorEmail,
		URL: "/r/" + r.ID,
	}
	if !r.CreatedAt.IsZero() {
		out.CreatedAt = r.CreatedAt.UTC().Format(time.RFC3339)
	}
	if !r.UpdatedAt.IsZero() {
		out.UpdatedAt = r.UpdatedAt.UTC().Format(time.RFC3339)
	}
	return out
}

// sharedResponseOf is what someone other than the author sees: the title and
// how it is shared, not who it is shared with.
func sharedResponseOf(r reports.Report, v *reports.Viewer) reportResponse {
	out := reportResponse{ID: r.ID, Title: r.Title, Visibility: string(r.Visibility), Version: r.Version, Invites: []string{}, URL: "/r/" + r.ID}
	if v != nil {
		out.AuthorEmail = r.AuthorEmail
	}
	if r.IsAuthor(v) {
		out = responseOf(r)
	}
	return out
}

// Create handles POST /api/v1/reports: a multipart body with a "title" field
// and one "file" part per file, the path inside the report in the part's
// filename. The report starts private, at version 1.
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	uc := auth.GetUserContext(r.Context())
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}
	upload, lerr := readUpload(w, r)
	if lerr != nil {
		httpio.WriteLoopRuntimeError(w, lerr)
		return
	}
	title, lerr := validTitle(upload.title)
	if lerr != nil {
		httpio.WriteLoopRuntimeError(w, lerr)
		return
	}

	report := reports.Report{
		ID: id.GenerateReportID(), TenantID: uc.TenantID, AuthorID: uc.UserID, AuthorEmail: strings.ToLower(uc.Email),
		Title: title, Visibility: reports.VisibilityPrivate, Version: 1,
		SizeBytes: upload.bundle.Bytes(), FileCount: upload.bundle.Files(),
	}
	ref := reports.ContentRef{TenantID: report.TenantID, ReportID: report.ID, Version: 1}
	if err := h.store(r, ref, upload.files); err != nil {
		slog.Error("reports: upload failed", "error", err, "tenant_id", uc.TenantID, "report_id", report.ID)
		_ = h.deps.Blobs.DeletePrefix(r.Context(), h.deps.Bucket, reports.ReportPrefix(report.TenantID, report.ID))
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	if err := h.deps.Store.Create(r.Context(), report); err != nil {
		slog.Error("reports: create failed", "error", err, "tenant_id", uc.TenantID, "report_id", report.ID)
		_ = h.deps.Blobs.DeletePrefix(r.Context(), h.deps.Bucket, reports.ReportPrefix(report.TenantID, report.ID))
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	created, err := h.deps.Store.Get(r.Context(), uc.TenantID, report.ID)
	if err != nil {
		created = report
	}
	httpio.WriteJSON(w, http.StatusCreated, responseOf(created))
}

// Publish handles POST /api/v1/reports/{id}/versions: the same multipart body
// as Create, without the title. The report moves to the next version and the
// files of the previous one are removed.
func (h *Handler) Publish(w http.ResponseWriter, r *http.Request) {
	uc, current, ok := h.authorReport(w, r)
	if !ok {
		return
	}
	upload, lerr := readUpload(w, r)
	if lerr != nil {
		httpio.WriteLoopRuntimeError(w, lerr)
		return
	}
	next := reports.ContentRef{TenantID: current.TenantID, ReportID: current.ID, Version: current.Version + 1}
	nextPrefix := reports.ObjectKey(next, "")
	if err := h.store(r, next, upload.files); err != nil {
		slog.Error("reports: upload failed", "error", err, "tenant_id", uc.TenantID, "report_id", current.ID)
		_ = h.deps.Blobs.DeletePrefix(r.Context(), h.deps.Bucket, nextPrefix)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	err := h.deps.Store.SetVersion(r.Context(), uc.TenantID, current.ID, current.Version, next.Version,
		upload.bundle.Bytes(), upload.bundle.Files())
	if err != nil {
		_ = h.deps.Blobs.DeletePrefix(r.Context(), h.deps.Bucket, nextPrefix)
		if errors.Is(err, reports.ErrVersionMoved) {
			httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInvalidRequest.Wrap(
				"another version of this report was published at the same time; publish again"))
			return
		}
		h.storeError(w, err, uc.TenantID, current.ID)
		return
	}
	previous := reports.ObjectKey(reports.ContentRef{TenantID: current.TenantID, ReportID: current.ID, Version: current.Version}, "")
	if err := h.deps.Blobs.DeletePrefix(r.Context(), h.deps.Bucket, previous); err != nil {
		slog.Warn("reports: the previous version's files were not removed", "error", err,
			"tenant_id", uc.TenantID, "report_id", current.ID, "prefix", previous)
	}
	h.writeReport(w, r, uc.TenantID, current.ID)
}

// List handles GET /api/v1/reports: the caller's own reports.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	uc := auth.GetUserContext(r.Context())
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}
	rows, err := h.deps.Store.ListByAuthor(r.Context(), uc.TenantID, uc.UserID)
	if err != nil {
		h.storeError(w, err, uc.TenantID, "")
		return
	}
	out := struct {
		Reports []reportResponse `json:"reports"`
	}{Reports: make([]reportResponse, 0, len(rows))}
	for _, row := range rows {
		out.Reports = append(out.Reports, responseOf(row))
	}
	httpio.WriteJSON(w, http.StatusOK, out)
}

// Get handles GET /api/v1/reports/{id}, for the author.
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	if _, report, ok := h.authorReport(w, r); ok {
		httpio.WriteJSON(w, http.StatusOK, responseOf(report))
	}
}

type updateRequest struct {
	Title      *string   `json:"title"`
	Visibility *string   `json:"visibility"`
	Invites    *[]string `json:"invites"`
}

// Update handles PATCH /api/v1/reports/{id}: the title, the visibility and
// the invited emails, each optional. Invites replace the previous list.
func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	uc, current, ok := h.authorReport(w, r)
	if !ok {
		return
	}
	var req updateRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInvalidRequest.Wrap("the body must be a JSON object"))
		return
	}
	title, visibility := current.Title, current.Visibility
	if req.Title != nil {
		t, lerr := validTitle(*req.Title)
		if lerr != nil {
			httpio.WriteLoopRuntimeError(w, lerr)
			return
		}
		title = t
	}
	if req.Visibility != nil {
		v, err := reports.ParseVisibility(*req.Visibility)
		if err != nil {
			httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInvalidRequest.Wrap(err.Error()))
			return
		}
		visibility = v
	}
	var invites []string
	if req.Invites != nil {
		normalised, err := reports.NormaliseInvites(*req.Invites)
		if err != nil {
			httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInvalidRequest.Wrap(err.Error()))
			return
		}
		invites = normalised
	}

	if title != current.Title || visibility != current.Visibility {
		if err := h.deps.Store.Update(r.Context(), uc.TenantID, current.ID, title, visibility); err != nil {
			h.storeError(w, err, uc.TenantID, current.ID)
			return
		}
	}
	if req.Invites != nil {
		if err := h.deps.Store.SetInvites(r.Context(), uc.TenantID, current.ID, invites); err != nil {
			h.storeError(w, err, uc.TenantID, current.ID)
			return
		}
	}
	h.writeReport(w, r, uc.TenantID, current.ID)
}

// Delete handles DELETE /api/v1/reports/{id}: the report, its invites and its
// files.
func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	uc, current, ok := h.authorReport(w, r)
	if !ok {
		return
	}
	if err := h.deps.Store.Delete(r.Context(), uc.TenantID, current.ID); err != nil {
		h.storeError(w, err, uc.TenantID, current.ID)
		return
	}
	prefix := reports.ReportPrefix(current.TenantID, current.ID)
	if err := h.deps.Blobs.DeletePrefix(r.Context(), h.deps.Bucket, prefix); err != nil {
		slog.Warn("reports: files left after delete", "error", err, "tenant_id", uc.TenantID, "report_id", current.ID, "prefix", prefix)
	}
	w.WriteHeader(http.StatusNoContent)
}

type viewResponse struct {
	ContentURL string         `json:"content_url"`
	ExpiresAt  string         `json:"expires_at"`
	Report     reportResponse `json:"report"`
}

// View handles GET /api/v1/reports/{id}/view for a signed-in caller of any
// tenant: the author, an invited email or anyone for a public report.
func (h *Handler) View(w http.ResponseWriter, r *http.Request) {
	uc := auth.GetUserContext(r.Context())
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}
	h.view(w, r, &reports.Viewer{UserID: uc.UserID, TenantID: uc.TenantID, Email: uc.Email})
}

// PublicView handles GET /api/v1/public/reports/{id}/view, without a session:
// only a public report opens.
func (h *Handler) PublicView(w http.ResponseWriter, r *http.Request) {
	h.view(w, r, nil)
}

func (h *Handler) view(w http.ResponseWriter, r *http.Request, viewer *reports.Viewer) {
	reportID := chi.URLParam(r, "id")
	report, err := h.deps.Finder.Find(r.Context(), reportID)
	if err != nil {
		if !errors.Is(err, reports.ErrNotFound) {
			slog.Error("reports: view lookup failed", "error", err, "report_id", reportID)
			httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
			return
		}
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrReportNotFound)
		return
	}
	if !reports.CanView(report, viewer) {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrReportNotFound)
		return
	}
	expires := h.now().Add(ContentTokenTTL)
	token := reports.SignContentToken(h.deps.ContentKey,
		reports.ContentRef{TenantID: report.TenantID, ReportID: report.ID, Version: report.Version}, expires)
	w.Header().Set("Cache-Control", "no-store")
	httpio.WriteJSON(w, http.StatusOK, viewResponse{
		ContentURL: fmt.Sprintf("https://%s/c/%s/", h.deps.ContentHost, token),
		ExpiresAt:  expires.UTC().Format(time.RFC3339),
		Report:     sharedResponseOf(report, viewer),
	})
}

// authorReport loads the report named in the path for its author. Anyone else
// gets the same 404 as for a report that does not exist.
func (h *Handler) authorReport(w http.ResponseWriter, r *http.Request) (*auth.UserContext, reports.Report, bool) {
	uc := auth.GetUserContext(r.Context())
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return nil, reports.Report{}, false
	}
	reportID := chi.URLParam(r, "id")
	report, err := h.deps.Store.Get(r.Context(), uc.TenantID, reportID)
	if err != nil {
		h.storeError(w, err, uc.TenantID, reportID)
		return nil, reports.Report{}, false
	}
	if !report.IsAuthor(&reports.Viewer{UserID: uc.UserID, TenantID: uc.TenantID}) {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrReportNotFound)
		return nil, reports.Report{}, false
	}
	return uc, report, true
}

func (h *Handler) writeReport(w http.ResponseWriter, r *http.Request, tenantID, reportID string) {
	report, err := h.deps.Store.Get(r.Context(), tenantID, reportID)
	if err != nil {
		h.storeError(w, err, tenantID, reportID)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, responseOf(report))
}

func (h *Handler) storeError(w http.ResponseWriter, err error, tenantID, reportID string) {
	if errors.Is(err, reports.ErrNotFound) {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrReportNotFound)
		return
	}
	slog.Error("reports: store failed", "error", err, "tenant_id", tenantID, "report_id", reportID)
	httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
}

// store uploads every file of one version.
func (h *Handler) store(r *http.Request, ref reports.ContentRef, files []uploadedFile) error {
	for _, f := range files {
		if err := h.deps.Blobs.Upload(r.Context(), h.deps.Bucket, reports.ObjectKey(ref, f.path), bytes.NewReader(f.content)); err != nil {
			return fmt.Errorf("upload %s: %w", f.path, err)
		}
	}
	return nil
}

type uploadedFile struct {
	path    string
	content []byte
}

type upload struct {
	title  string
	files  []uploadedFile
	bundle *reports.Bundle
}

// readUpload reads and checks the whole multipart body before anything is
// stored, so a refused bundle leaves nothing behind.
func readUpload(w http.ResponseWriter, r *http.Request) (*upload, *loopruntimeerrors.LoopRuntimeError) {
	r.Body = http.MaxBytesReader(w, r.Body, reports.MaxBundleBytes+multipartOverhead)
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, loopruntimeerrors.ErrInvalidRequest.Wrap("the body must be multipart/form-data with one \"file\" part per file")
	}
	out := &upload{bundle: reports.NewBundle()}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, uploadReadError(err)
		}
		lerr := out.add(part)
		_ = part.Close()
		if lerr != nil {
			return nil, lerr
		}
	}
	if err := out.bundle.Complete(); err != nil {
		return nil, loopruntimeerrors.ErrInvalidRequest.Wrap(err.Error())
	}
	return out, nil
}

func (u *upload) add(part *multipart.Part) *loopruntimeerrors.LoopRuntimeError {
	switch part.FormName() {
	case "title":
		raw, err := io.ReadAll(io.LimitReader(part, 4<<10))
		if err != nil {
			return uploadReadError(err)
		}
		u.title = string(raw)
		return nil
	case "file":
	default:
		return loopruntimeerrors.ErrInvalidRequest.Wrap(fmt.Sprintf("unexpected form field %q; send \"title\" and \"file\" parts", part.FormName()))
	}
	// Part.FileName keeps only the last element of the path; the path inside
	// the report is read from the header as it was sent.
	_, params, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
	filePath := params["filename"]
	if err != nil || filePath == "" {
		return loopruntimeerrors.ErrInvalidRequest.Wrap("each \"file\" part needs a filename, the path inside the report")
	}
	remaining := int64(reports.MaxBundleBytes) - u.bundle.Bytes()
	content, err := io.ReadAll(io.LimitReader(part, remaining+1))
	if err != nil {
		return uploadReadError(err)
	}
	if err := u.bundle.Add(filePath, int64(len(content))); err != nil {
		if int64(len(content)) > remaining {
			return loopruntimeerrors.ErrPayloadTooLarge.Wrap(err.Error())
		}
		return loopruntimeerrors.ErrInvalidRequest.Wrap(err.Error())
	}
	u.files = append(u.files, uploadedFile{path: filePath, content: content})
	return nil
}

func uploadReadError(err error) *loopruntimeerrors.LoopRuntimeError {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return loopruntimeerrors.ErrPayloadTooLarge.Wrap("a report holds at most 16 MiB across its files")
	}
	return loopruntimeerrors.ErrInvalidRequest.Wrap("the multipart body could not be read")
}

func validTitle(raw string) (string, *loopruntimeerrors.LoopRuntimeError) {
	title := strings.TrimSpace(raw)
	if title == "" {
		return "", loopruntimeerrors.ErrMissingField.Wrap("title is required")
	}
	if !utf8.ValidString(title) || utf8.RuneCountInString(title) > maxTitleLength {
		return "", loopruntimeerrors.ErrInvalidRequest.Wrap(fmt.Sprintf("title must be valid text of at most %d characters", maxTitleLength))
	}
	return title, nil
}
