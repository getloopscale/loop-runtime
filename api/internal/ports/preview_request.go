// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

// CreatePreviewRequest is the JSON payload accepted by the Create handler.
// Field names match the CLI's preview shape and the github.PullRequestEvent
// fields used by the webhook handler.
//
// tenantID is private and never read from the request body — it is injected
// by trusted callers (HTTP handler, GitHub webhook handler) from the
// authenticated context to prevent cross-tenant creations.
type CreatePreviewRequest struct {
	ProjectID      string `json:"project_id"`
	PRNumber       int    `json:"pr_number"`
	Branch         string `json:"branch"`
	CommitSHA      string `json:"commit_sha"`
	RepoFullName   string `json:"repo_full_name,omitempty"`
	InstallationID int64  `json:"installation_id,omitempty"`
	TTLHours       int    `json:"ttl_hours,omitempty"` // 0 = use default (72h)

	// DescriptorApps holds the apps of the deploy descriptor at the PR commit,
	// as descriptor.Parse resolved them. When set, the preview builds them; empty
	// means the commit has no descriptor, and the preview builds the apps of the
	// latest successful build.
	//
	// Excluded from JSON (only set by trusted webhook callers).
	DescriptorApps map[string]DescriptorApp `json:"-"`

	// SourceDigest and SourceSize name the archive the webhook staged for the
	// commit. When set, the build is refused if the commit resolves to another
	// archive. Set only by trusted webhook callers.
	SourceDigest string `json:"-"`
	SourceSize   int64  `json:"-"`

	tenantID string // injected from middleware; never deserialized
}

// TenantID returns the resolved tenant ID injected by the trusted caller.
func (req *CreatePreviewRequest) TenantID() string { return req.tenantID }

// SetTenantID allows trusted callers (HTTP handler, webhook handler) to inject
// the resolved tenant before forwarding to the service.
func (req *CreatePreviewRequest) SetTenantID(t string) { req.tenantID = t }

// DescriptorApp is one app of a deploy descriptor with its defaults applied, the
// fields of descriptor.App. The port carries a copy so it imports nothing.
type DescriptorApp struct {
	Runtime     string
	Start       string
	Type        string
	Path        string
	Port        int // 0 for a worker and a run
	Healthcheck string
	Timeout     int // seconds; 0 for a server and a worker
	Replicas    int // 0 when the descriptor leaves the count to the platform
	Autoscaling *DescriptorAutoscaling
	Secrets     []string
}

// DescriptorAutoscaling is the replica range of a DescriptorApp.
type DescriptorAutoscaling struct {
	Min, Max, TargetCPU int
}
