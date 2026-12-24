// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/archive"
	"github.com/getloopscale/loop-runtime/api/internal/descriptor"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"

	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// AutoDeployConfig holds configuration for auto-deploy on push.
//
// INVARIANT (cell-1-activation-plan T1.4 / ADR C11 path 3):
// Auto-deploy MUST NOT set tenant.cell_id from webhook payload. Cell
// placement is operator-only via POST /api/v1/admin/tenants/pin (see
// MEET-INFRA-NORMALIZE-T3-multi-cell C8 + admin_pin_cell.go). The webhook
// path inherits the tenant's CURRENT cell_id from the database — never
// overrides it. Drift here lets any GitHub push silently re-pin a tenant
// across cells, breaking placement layer's capacity gate semantics.
// Verified by: TestAdminPinCell_AuthzInvariantC11Path3_NoCellIDInWebhookPath
// (admin_pin_cell_test.go) + grep regression in cell2-activation-gates.sh
// gate_c11.
type AutoDeployConfig struct {
	AppClient      *AppClient
	BuildCanceller BuildCanceller
	// ObjectStore and SourceArchives are required: a commit's source is the
	// canonical archive stored under its digest and recorded under the commit,
	// which is what the build of that commit downloads and verifies.
	ObjectStore    ObjectUploader
	SourceArchives sourcearchive.Registry
	BuildSubmitter BuildSubmitter
	SourceBucket   string // S3 bucket for source archives (default: "loop-runtime-builds")
	// SourceDownloadBytes bounds the GitHub tarball as it is downloaded
	// (sourcearchive.MaxArchiveBytes when zero), and SourceTreeLimits what it
	// may expand to (archive.DefaultLimits when zero).
	SourceDownloadBytes int64
	SourceTreeLimits    archive.Limits
	Logger              *slog.Logger
	// BusyRetryEvery and BusyWait bound how a push waits for an environment
	// that is deploying: one submit attempt per BusyRetryEvery, for at most
	// BusyWait. Zero takes the defaults (15 seconds, 20 minutes).
	BusyRetryEvery time.Duration
	BusyWait       time.Duration
	// BranchHead reads the commit at the head of the pushed branch. Nil reads
	// it from GitHub through AppClient.
	BranchHead func(ctx context.Context, req PushRequest) (string, error)
	// BuildQuota gates a push on the plan's builds per month, the limit the
	// deploy route enforces. Nil builds every push.
	BuildQuota BuildQuota
	// SourceTree opens the unpacked source of a commit for reading. Nil reads
	// it from disk (os.DirFS); tests inject a tree whose reads fail. The tree
	// tells a link from a file, so a linked descriptor is refused as on disk.
	SourceTree func(dir string) fs.ReadLinkFS
}

const (
	defaultBusyRetryEvery = 15 * time.Second
	defaultBusyWait       = 20 * time.Minute
)

// ObjectUploader uploads objects to S3 (DIP — same as routes.ObjectUploader).
type ObjectUploader interface {
	Upload(ctx context.Context, bucket, key string, data io.Reader) error
}

// BuildSubmitter submits builds (DIP — subset of BuildOrchestrator).
type BuildSubmitter interface {
	SubmitBuildFromWebhook(ctx context.Context, req WebhookBuildRequest) error
}

// BuildCanceller cancels queued builds for an environment (DIP).
// Used to implement superseded-push: newer push cancels older QUEUED builds.
type BuildCanceller interface {
	CancelQueuedBuilds(ctx context.Context, tenantID, projectID, environment string) (int, error)
}

// WebhookBuildRequest contains everything needed to submit a build from a webhook push.
type WebhookBuildRequest struct {
	TenantID       string
	ProjectName    string
	Environment    string
	CommitSHA      string
	InstallationID int64
	RepoFullName   string
	Branch         string
	CommitMessage  string
	SenderLogin    string
	Descriptor     *descriptor.Descriptor
	// SourceDigest and SourceSize name the archive this push packed; the build
	// is refused when the commit resolves to another one.
	SourceDigest string
	SourceSize   int64
}

// AutoDeployer handles auto-deploy on push events.
type AutoDeployer struct {
	cfg AutoDeployConfig
}

// NewAutoDeployer creates a new AutoDeployer.
func NewAutoDeployer(cfg AutoDeployConfig) *AutoDeployer {
	return &AutoDeployer{cfg: cfg}
}

// PushRequest is one push to deploy: the repository and commit, the GitHub
// App installation that can read it, the LoopRuntime project it is linked to, and the
// commit metadata recorded on the build.
type PushRequest struct {
	RepoFullName   string
	Branch         string
	CommitSHA      string
	InstallationID int64
	TenantID       string
	ProjectName    string
	CommitMessage  string
	SenderLogin    string
}

const (
	// autoDeployEnvironment is the environment a push to the default branch
	// deploys to.
	autoDeployEnvironment = "production"
	defaultSourceBucket   = "loop-runtime-builds"
)

// HandlePush processes a push event and triggers a deploy if the repo is linked.
// This is called asynchronously from the webhook handler.
func (d *AutoDeployer) HandlePush(ctx context.Context, req PushRequest) error {
	ctx, span := otel.Tracer("loop-runtime-api").Start(ctx, "loop-runtime.api.github.autodeploy",
		trace.WithAttributes(
			attribute.String("loop-runtime.github.repo", req.RepoFullName),
			attribute.String("loop-runtime.github.commit_sha", req.CommitSHA),
		))
	defer span.End()

	log := d.cfg.Logger.With("repo", req.RepoFullName, "branch", req.Branch,
		"sha", req.CommitSHA, "project", req.ProjectName)
	log.Info("auto-deploy: starting")

	owner, repo, err := splitRepoFullName(req.RepoFullName)
	if err != nil {
		return err
	}
	refused, err := d.refusedByBuildQuota(ctx, log, req, owner, repo)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	if refused {
		return nil
	}
	src, err := d.packSource(ctx, req.InstallationID, owner, repo, req.CommitSHA)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("auto-deploy: %w", err)
	}
	defer src.Close()

	loopRuntimeYaml, err := DeployDescriptorInFS(d.sourceTree(src.Tree))
	if err != nil {
		// Not deployable by the same rule Connect applies: nothing to build.
		log.Warn("auto-deploy: repository is not deployable, skipping", "error", err)
		d.markCommitUndeployable(log, req, owner, repo, err)
		return nil
	}
	log.Info("auto-deploy: deploy descriptor found", "project_in_yaml", loopRuntimeYaml.Project, "apps", len(loopRuntimeYaml.Apps))

	if err := d.stageSource(ctx, src, req.TenantID, req.CommitSHA); err != nil {
		return fmt.Errorf("auto-deploy: %w", err)
	}

	d.cancelSupersededBuilds(ctx, log, req)
	if err := d.submitBuild(ctx, log, req, loopRuntimeYaml, src.Archive); err != nil {
		return err
	}
	d.markCommitPending(log, req, owner, repo)
	return nil
}

// cancelSupersededBuilds cancels older QUEUED builds for the environment
// (MEET-044 P0): the LATEST push deploys, not the first. Best-effort.
func (d *AutoDeployer) cancelSupersededBuilds(ctx context.Context, log *slog.Logger, req PushRequest) {
	if d.cfg.BuildCanceller == nil {
		return
	}
	cancelled, err := d.cfg.BuildCanceller.CancelQueuedBuilds(ctx, req.TenantID, req.ProjectName, autoDeployEnvironment)
	if err != nil {
		log.Warn("auto-deploy: cancel queued builds failed (non-fatal)", "error", err)
	} else if cancelled > 0 {
		log.Info("auto-deploy: cancelled superseded builds", "count", cancelled)
	}
}

func (d *AutoDeployer) submitBuild(ctx context.Context, log *slog.Logger, req PushRequest, loopRuntimeYaml *descriptor.Descriptor, packed sourcearchive.Archive) error {
	if d.cfg.BuildSubmitter == nil {
		log.Info("auto-deploy: build submitter not configured (webhook-only mode)")
		return nil
	}
	build := WebhookBuildRequest{
		TenantID:       req.TenantID,
		ProjectName:    req.ProjectName,
		Environment:    autoDeployEnvironment,
		CommitSHA:      req.CommitSHA,
		InstallationID: req.InstallationID,
		RepoFullName:   req.RepoFullName,
		Branch:         req.Branch,
		CommitMessage:  req.CommitMessage,
		SenderLogin:    req.SenderLogin,
		Descriptor:     loopRuntimeYaml,
		SourceDigest:   packed.Digest,
		SourceSize:     packed.Size,
	}
	retryEvery, wait := d.cfg.BusyRetryEvery, d.cfg.BusyWait
	if retryEvery <= 0 {
		retryEvery = defaultBusyRetryEvery
	}
	if wait <= 0 {
		wait = defaultBusyWait
	}
	deadline := time.Now().Add(wait)

	// An environment takes one deploy at a time. A push that lands during one
	// was refused once and never built (#125); it now waits for the
	// environment, and gives way when the branch moved on, because the newer
	// push has a handler of its own and only the newest commit must be built.
	for {
		err := d.cfg.BuildSubmitter.SubmitBuildFromWebhook(ctx, build)
		if err == nil {
			log.Info("auto-deploy: build submitted successfully")
			return nil
		}
		if !errors.Is(err, loopruntimeerrors.ErrDeployInProgress) {
			return fmt.Errorf("auto-deploy: submit build: %w", err)
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("auto-deploy: the environment was still deploying after %s, so commit %s was not built: %w", wait, req.CommitSHA, err)
		}
		log.Info("auto-deploy: the environment is deploying; the push waits", "retry_in", retryEvery.String())
		select {
		case <-ctx.Done():
			return fmt.Errorf("auto-deploy: stopped while commit %s waited for the environment: %w", req.CommitSHA, ctx.Err())
		case <-time.After(retryEvery):
		}
		head, headErr := d.branchHead(ctx, req)
		if headErr != nil {
			log.Warn("auto-deploy: could not read the branch head while waiting; the push keeps waiting", "error", headErr)
			continue
		}
		if head != req.CommitSHA {
			log.Info("auto-deploy: a newer commit was pushed while this one waited; skipping it", "head", head)
			return nil
		}
	}
}

func (d *AutoDeployer) branchHead(ctx context.Context, req PushRequest) (string, error) {
	if d.cfg.BranchHead != nil {
		return d.cfg.BranchHead(ctx, req)
	}
	owner, repo, err := splitRepoFullName(req.RepoFullName)
	if err != nil {
		return "", err
	}
	head, err := d.cfg.AppClient.GetHeadCommit(ctx, req.InstallationID, owner, repo, req.Branch)
	if err != nil {
		return "", err
	}
	return head.SHA, nil
}

// markCommitPending sets the commit status to pending. It is a fire-and-forget
// side-effect that outlives HandlePush: inheriting the caller's ctx would
// cancel the update the moment the HTTP handler returns, so it runs detached
// with its own 30s bound.
func (d *AutoDeployer) markCommitPending(log *slog.Logger, req PushRequest, owner, repo string) {
	if d.cfg.AppClient == nil {
		return
	}
	go func() { //nolint:gosec // G118 expected: detached fire-and-forget commit-status update
		statusCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := d.cfg.AppClient.SetCommitStatus(statusCtx, req.InstallationID, owner, repo, req.CommitSHA, CommitStatus{
			State:       "pending",
			Description: "Deploying to production...",
			Context:     DeployStatusContext,
		}); err != nil {
			log.Warn("auto-deploy: set commit status failed", "error", err)
		} else {
			log.Info("auto-deploy: commit status set to pending")
		}
	}()
}

// markCommitUndeployable tells the person who pushed that nothing was built,
// and why. Without it the push leaves no trace on GitHub: no build exists to
// report on, so no later status would ever arrive.
func (d *AutoDeployer) markCommitUndeployable(log *slog.Logger, req PushRequest, owner, repo string, cause error) {
	if d.cfg.AppClient == nil {
		return
	}
	description := DeployDescriptorPath + " was not found at the repository root, so nothing was deployed."
	var invalid *InvalidDeployDescriptorError
	if errors.As(cause, &invalid) {
		description = invalid.Error()
		if n := len(invalid.Problems); n > 1 {
			// The status holds 140 characters: the first problem, and how many
			// more loopscale validate lists.
			description = fmt.Sprintf("%s is invalid: %s (and %d more; run loopscale validate)", invalid.file(), invalid.Problems[0], n-1)
		}
	}
	// Detached for the reason markCommitPending gives; it waits, because
	// HandlePush returns right after and there is nothing else to run.
	statusCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := d.cfg.AppClient.SetCommitStatus(statusCtx, req.InstallationID, owner, repo, req.CommitSHA, CommitStatus{
		State:       "failure",
		Description: fitCommitStatusDescription(description),
		Context:     DeployStatusContext,
	}); err != nil {
		log.Warn("auto-deploy: set commit status failed", "error", err)
		return
	}
	log.Info("auto-deploy: commit marked as failure, the repository is not deployable")
}

// PrepareSourceBundle downloads the repo tarball at the given commit and
// stages it as the commit's canonical source archive (stageSource).
// Idempotent: the same commit packs to the same digest and object.
//
// Shared between push auto-deploy and PR preview deploy (called by
// PreviewDeployer before triggering CreatePreview). Without this, the build of
// the preview has no archive to resolve its commit to and is refused.
//
// It also returns the deploy descriptor (ParseDeployDescriptor), whose apps
// the preview builds. A repository with no descriptor returns nil and still
// uploads: the preview then inherits the apps of the latest successful build.
// A descriptor that ParseDeployDescriptor refuses fails the commit's status
// with the refusal and returns the error, so no preview is built.
func (d *AutoDeployer) PrepareSourceBundle(ctx context.Context, repoFullName, commitSHA string, installationID int64, tenantID string) (PreparedSource, error) {
	log := d.cfg.Logger.With("repo", repoFullName, "sha", commitSHA, "tenant", tenantID)

	owner, repo, err := splitRepoFullName(repoFullName)
	if err != nil {
		return PreparedSource{}, err
	}
	log.Info("prepare-source-bundle: downloading tarball")
	src, err := d.packSource(ctx, installationID, owner, repo, commitSHA)
	if err != nil {
		return PreparedSource{}, fmt.Errorf("prepare-source-bundle: %w", err)
	}
	defer src.Close()

	loopRuntimeYaml, descriptorErr := DeployDescriptorInFS(d.sourceTree(src.Tree))
	var invalid *InvalidDeployDescriptorError
	switch {
	case errors.As(descriptorErr, &invalid):
		// A descriptor the push would refuse is refused here too, by name: the
		// apps of the last build are not what the pull request declares (#1375).
		log.Warn("prepare-source-bundle: the deploy descriptor is invalid, no preview is built", "error", descriptorErr)
		d.markCommitUndeployable(log, PushRequest{InstallationID: installationID, CommitSHA: commitSHA}, owner, repo, descriptorErr)
		return PreparedSource{}, fmt.Errorf("prepare-source-bundle: %w", descriptorErr)
	case errors.Is(descriptorErr, ErrNoDeployDescriptor):
		log.Warn("prepare-source-bundle: repository has no deploy descriptor; the preview falls back to the last build's apps")
		loopRuntimeYaml = nil
	case descriptorErr != nil:
		// A descriptor that is there and cannot be read is not an absent one:
		// the last build's apps may not be what the commit declares.
		return PreparedSource{}, fmt.Errorf("prepare-source-bundle: %w", descriptorErr)
	default:
		log.Info("prepare-source-bundle: deploy descriptor parsed", "apps", len(loopRuntimeYaml.Apps))
	}

	if err := d.stageSource(ctx, src, tenantID, commitSHA); err != nil {
		return PreparedSource{}, fmt.Errorf("prepare-source-bundle: %w", err)
	}
	return PreparedSource{Descriptor: loopRuntimeYaml, Archive: src.Archive}, nil
}

// sourceTree opens the unpacked source at dir (AutoDeployConfig.SourceTree).
func (d *AutoDeployer) sourceTree(dir string) fs.ReadLinkFS {
	if d.cfg.SourceTree != nil {
		return d.cfg.SourceTree(dir)
	}
	return diskTree(dir)
}

// diskTree is the tree on disk at dir. os.DirFS implements fs.ReadLinkFS since
// Go 1.25.
func diskTree(dir string) fs.ReadLinkFS {
	return os.DirFS(dir).(fs.ReadLinkFS)
}

func splitRepoFullName(repoFullName string) (owner, repo string, err error) {
	owner, repo, ok := splitOwnerRepo(repoFullName)
	if !ok {
		return "", "", fmt.Errorf("invalid repo name: %s", repoFullName)
	}
	return owner, repo, nil
}

// packSource downloads the GitHub tarball of a commit, bounded by
// SourceDownloadBytes, and packs it (its entries sit under one
// "owner-repo-sha/" directory, stripped here) into the canonical archive. The
// deploy descriptor is then read from the validated tree, never from the raw
// tarball.
func (d *AutoDeployer) packSource(ctx context.Context, installationID int64, owner, repo, commitSHA string) (*sourcearchive.Packed, error) {
	body, err := d.cfg.AppClient.DownloadSource(ctx, installationID, owner, repo, commitSHA)
	if err != nil {
		return nil, fmt.Errorf("download source: %w", err)
	}
	defer func() { _ = body.Close() }()

	f, err := os.CreateTemp("", "loop-runtime-github-source-*.tar.gz")
	if err != nil {
		return nil, fmt.Errorf("create temp file: %w", err)
	}
	defer func() {
		_ = f.Close()
		_ = os.Remove(f.Name())
	}()
	limit := d.cfg.SourceDownloadBytes
	if limit <= 0 {
		limit = sourcearchive.MaxArchiveBytes
	}
	n, err := io.Copy(f, io.LimitReader(body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("save tarball: %w", err)
	}
	if n > limit {
		return nil, fmt.Errorf("%w: the tarball of %s is past %d bytes", sourcearchive.ErrArchiveTooLarge, commitSHA, limit)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewind tarball: %w", err)
	}
	packed, err := sourcearchive.Pack(f, 1, d.cfg.SourceTreeLimits)
	if err != nil {
		return nil, fmt.Errorf("pack source of %s: %w", commitSHA, err)
	}
	return packed, nil
}

// stageSource stores the packed archive under its digest and publishes it
// under the commit. No Git runs: the archive is the whole of what a build of this
// commit receives, and the commit is kept as provenance.
func (d *AutoDeployer) stageSource(ctx context.Context, src *sourcearchive.Packed, tenantID, commitSHA string) error {
	if d.cfg.ObjectStore == nil || d.cfg.SourceArchives == nil {
		return errors.New("stage source: object storage and the source registry are both required")
	}
	bucket := d.cfg.SourceBucket
	if bucket == "" {
		bucket = defaultSourceBucket
	}
	// Published: the commit resolves only once its object is stored.
	rec := sourcearchive.Record{Archive: src.Archive, Origin: sourcearchive.OriginGitHub, CommitSHA: commitSHA}
	stored := ""
	if err := d.cfg.SourceArchives.Publish(ctx, tenantID, commitSHA, rec, func(ctx context.Context, key string) error {
		stored = key
		return src.Upload(ctx, d.cfg.ObjectStore, bucket, key)
	}); err != nil {
		return fmt.Errorf("stage source of %s: %w", commitSHA, err)
	}
	// stored is empty when another reference of the same archive already had its object.
	d.cfg.Logger.Info("source archive staged", "bucket", bucket,
		"key", stored, "digest", src.Digest, "sha", commitSHA, "bytes", src.Size)
	return nil
}

// --- deploy descriptor extraction ---

// DeployDescriptorIn reads the deploy descriptor at the root of a validated
// tree on disk; see DeployDescriptorInFS.
func DeployDescriptorIn(tree string) (*descriptor.Descriptor, error) {
	return DeployDescriptorInFS(diskTree(tree))
}

// DeployDescriptorInFS reads the deploy descriptor at the root of tree and
// applies ParseDeployDescriptorFile to it; ErrNoDeployDescriptor when the tree
// holds none. A repository may carry more than one of the names; the first in
// DeployDescriptorPaths wins. A descriptor that is there but cannot be read
// returns that error as is, never ErrNoDeployDescriptor. tree is an
// fs.ReadLinkFS because fs.Lstat on any other fs.FS follows links, and a
// descriptor that is a link must be refused.
func DeployDescriptorInFS(tree fs.ReadLinkFS) (*descriptor.Descriptor, error) {
	for _, name := range DeployDescriptorPaths {
		info, err := fs.Lstat(tree, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", name, err)
		}
		if !info.Mode().IsRegular() {
			return nil, &InvalidDeployDescriptorError{Path: name, Reason: "must be a regular file."}
		}
		if info.Size() > descriptor.MaxBytes {
			return nil, &InvalidDeployDescriptorError{Path: name, Reason: fmt.Sprintf("is %d bytes, past the %d bytes a descriptor may have.", info.Size(), descriptor.MaxBytes)}
		}
		data, err := fs.ReadFile(tree, name)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		return ParseDeployDescriptorFile(name, data)
	}
	return nil, ErrNoDeployDescriptor
}

// ErrNoDeployDescriptor is a source tree with no descriptor at its root.
var ErrNoDeployDescriptor = fmt.Errorf("%s not found in tarball", DeployDescriptorPath)
