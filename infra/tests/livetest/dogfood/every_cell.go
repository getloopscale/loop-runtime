// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
)

// The every-cell journey pins one new tenant on each cell of the platform and deploys an app
// there (#1002). These are the reads and the call it makes besides the engine's: the cells,
// from the ClusterCredentials on core; the operator secret of the admin routes, from the
// Secret External Secrets writes on core; the pin; and where the tenant and its app ended up.

// platformNamespace is where loop-runtime-api, its ClusterCredentials, its Tenant resources
// and the Secret of its admin routes live on core.
const platformNamespace = "loop-runtime-system"

// AdminSecretName and AdminSecretKey are the Secret and key the admin routes read their
// operator secret from (LOOP_RUNTIME_ADMIN_SERVICE_AUTH_SECRET).
const (
	AdminSecretName = "loop-runtime-api-admin"
	AdminSecretKey  = "LOOP_RUNTIME_ADMIN_SERVICE_AUTH_SECRET"
)

// PlatformCell is a cell the API knows a cluster for.
type PlatformCell struct {
	ID string
	// Connected is false when a ClusterCredential of the cell reports the API cannot reach it.
	Connected bool
	// Delivery is the cell's spec.delivery: GitOps or Operator.
	Delivery string
	// RegistryWriter is true when a ClusterCredential of the cell names its registry writer,
	// the cells the tenant operator renews a writer token for.
	RegistryWriter bool
}

// PlatformCells lists the cells of the ClusterCredentials on the core context, each once, in
// order. A credential without a cell (build, core) is not a cell. No cell at all is an error:
// the journey would deploy nowhere and pass.
func PlatformCells(ctx context.Context, kubectl Kubectl, core string) ([]PlatformCell, error) {
	out, err := kubectl(ctx, "--context", core, "-n", platformNamespace, "get", "clustercredentials.runtime.getloopscale.com", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("list the ClusterCredentials on %s: %w", core, err)
	}
	var list struct {
		Items []struct {
			Spec struct {
				CellID         string `json:"cellID"`
				Delivery       string `json:"delivery"`
				RegistryWriter *struct {
					SecretRef struct {
						Name string `json:"name"`
					} `json:"secretRef"`
				} `json:"registryWriter"`
			} `json:"spec"`
			Status struct {
				Connected bool `json:"connected"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("the ClusterCredentials on %s are not JSON: %w", core, err)
	}
	connected := map[string]bool{}
	delivery := map[string]string{}
	writer := map[string]bool{}
	for _, item := range list.Items {
		id := item.Spec.CellID
		if id == "" {
			continue
		}
		before, seen := connected[id]
		connected[id] = item.Status.Connected && (!seen || before)
		// The CRD defaults an absent spec.delivery to GitOps. A cell any of whose credentials
		// says Operator is the operator's: Argo CD writes nothing there.
		d := item.Spec.Delivery
		if d == "" {
			d = "GitOps"
		}
		if delivery[id] != "Operator" {
			delivery[id] = d
		}
		if item.Spec.RegistryWriter != nil && item.Spec.RegistryWriter.SecretRef.Name != "" {
			writer[id] = true
		}
	}
	if len(connected) == 0 {
		return nil, fmt.Errorf("no ClusterCredential on %s names a cell: the API has no cell to deploy to", core)
	}
	cells := make([]PlatformCell, 0, len(connected))
	for id, ok := range connected {
		cells = append(cells, PlatformCell{ID: id, Connected: ok, Delivery: delivery[id], RegistryWriter: writer[id]})
	}
	sort.Slice(cells, func(i, j int) bool { return cells[i].ID < cells[j].ID })
	return cells, nil
}

// CellsWithoutCredential returns the cell contexts of the run that no ClusterCredential names:
// cells the API cannot place a tenant on, which the journey must not leave out quietly.
func CellsWithoutCredential(cells []PlatformCell, contexts []string) []string {
	var missing []string
	for _, context := range contexts {
		if !slices.ContainsFunc(cells, func(c PlatformCell) bool { return c.ID == context }) {
			missing = append(missing, context)
		}
	}
	return missing
}

// AdminServiceSecret reads the operator secret of the admin routes from the Secret on core.
// The value is returned and never put in an error.
func AdminServiceSecret(ctx context.Context, kubectl Kubectl, core string) (string, error) {
	out, err := kubectl(ctx, "--context", core, "-n", platformNamespace, "get", "secret", AdminSecretName,
		"-o", "jsonpath={.data."+AdminSecretKey+"}")
	if err != nil {
		return "", fmt.Errorf("read the Secret %s/%s on %s: %w", platformNamespace, AdminSecretName, core, err)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out))
	if err != nil {
		return "", fmt.Errorf("the key %s of the Secret %s/%s is not base64", AdminSecretKey, platformNamespace, AdminSecretName)
	}
	if len(raw) == 0 {
		return "", fmt.Errorf("the Secret %s/%s on %s has no %s: External Secrets writes it from the platform secret's api-admin-service-auth-secret",
			platformNamespace, AdminSecretName, core, AdminSecretKey)
	}
	return string(raw), nil
}

// PinnedTenant is the answer of POST /api/v1/admin/tenants/pin.
type PinnedTenant struct {
	TenantID     string `json:"tenant_id"`
	PreviousCell string `json:"previous_cell"`
	NewCell      string `json:"new_cell"`
	Updated      bool   `json:"updated"`
}

// PinTenant pins a tenant to a cell through the API's admin route at base, authenticated with
// the operator secret. A refusal gives the status and the API's answer, never the secret.
func PinTenant(ctx context.Context, client *http.Client, base, secret, tenantID, cellID string) (PinnedTenant, error) {
	const path = "/api/v1/admin/tenants/pin"
	body, err := json.Marshal(map[string]string{"tenant_id": tenantID, "cell_id": cellID})
	if err != nil {
		return PinnedTenant{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+path, bytes.NewReader(body))
	if err != nil {
		return PinnedTenant{}, fmt.Errorf("build POST %s: %w", path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Service-Auth", secret)
	resp, err := client.Do(req)
	if err != nil {
		return PinnedTenant{}, fmt.Errorf("POST %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return PinnedTenant{}, fmt.Errorf("POST %s: read the answer: %w", path, err)
	}
	answer := strings.TrimSpace(string(raw))
	if resp.StatusCode != http.StatusOK {
		why := ""
		if resp.StatusCode == http.StatusNotFound && !strings.Contains(answer, `"code"`) {
			why = " (the admin routes answer 404 while LOOP_RUNTIME_ADMIN_API is not true)"
		}
		if secret != "" {
			answer = strings.ReplaceAll(answer, secret, "[redacted]")
		}
		return PinnedTenant{}, fmt.Errorf("pin tenant %s to %s: POST %s answered HTTP %d%s: %s",
			tenantID, cellID, path, resp.StatusCode, why, truncate(answer, 400))
	}
	var pinned PinnedTenant
	if err := json.Unmarshal(raw, &pinned); err != nil {
		return PinnedTenant{}, fmt.Errorf("POST %s: the answer is not JSON: %w", path, err)
	}
	return pinned, nil
}

// TenantCell reads spec.cellID of a tenant's Tenant resource on core: the cell the operator
// deploys the tenant's environments to.
func TenantCell(ctx context.Context, kubectl Kubectl, core, tenantID string) (string, error) {
	out, err := kubectl(ctx, "--context", core, "-n", platformNamespace, "get", "tenants.runtime.getloopscale.com", tenantID,
		"-o", "jsonpath={.spec.cellID}")
	if err != nil {
		return "", fmt.Errorf("read the Tenant %s on %s: %w", tenantID, core, err)
	}
	return strings.TrimSpace(out), nil
}

// TokenTenant reads the team a session token names (its tenant_id claim, at the top level or
// under ext) without verifying the token: the API verifies it, the journey only needs the team
// to pin it before the first project.
func TokenTenant(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("the session token is not a JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", fmt.Errorf("the claims of the session token are not base64url: %w", err)
	}
	var claims struct {
		TenantID string `json:"tenant_id"`
		Ext      struct {
			TenantID string `json:"tenant_id"`
		} `json:"ext"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		return "", fmt.Errorf("the claims of the session token are not JSON: %w", err)
	}
	if claims.TenantID != "" {
		return claims.TenantID, nil
	}
	if claims.Ext.TenantID != "" {
		return claims.Ext.TenantID, nil
	}
	return "", errors.New("the session token names no team (no tenant_id claim)")
}

// CellsRunningRollout returns the cells, among contexts, that hold a Rollout. A cell that
// cannot be read is an error, never a cell without it.
func CellsRunningRollout(ctx context.Context, kubectl Kubectl, contexts []string, namespace, name string) ([]string, error) {
	var holding []string
	for _, cell := range contexts {
		out, err := kubectl(ctx, "--context", cell, "-n", namespace, "get", "rollouts.argoproj.io", name, "-o", "name", "--ignore-not-found")
		if err != nil {
			return nil, fmt.Errorf("look for the Rollout %s/%s on %s: %w", namespace, name, cell, err)
		}
		if strings.TrimSpace(out) != "" {
			holding = append(holding, cell)
		}
	}
	return holding, nil
}

// JoinCellFailures joins the error of each cell that failed, prefixed with its cell, in the
// order of the cells; nil when none failed.
func JoinCellFailures(results map[string]error) error {
	cells := make([]string, 0, len(results))
	for cell := range results {
		cells = append(cells, cell)
	}
	sort.Strings(cells)
	var failed []error
	for _, cell := range cells {
		if err := results[cell]; err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", cell, err))
		}
	}
	return errors.Join(failed...)
}

// GitOpsCells returns the cells Argo CD delivers. The every-cell journey deploys through Argo
// CD, which the write barrier of an operator cell refuses; the cell-operator-deploy journey
// covers those. None at all is an error: the journey would deploy nowhere and pass.
func GitOpsCells(cells []PlatformCell) ([]PlatformCell, error) {
	var gitops []PlatformCell
	for _, c := range cells {
		if c.Delivery == "GitOps" {
			gitops = append(gitops, c)
		}
	}
	if len(gitops) == 0 {
		return nil, fmt.Errorf("none of the %d cells delivers through GitOps: the every-cell journey has no cell to deploy to", len(cells))
	}
	return gitops, nil
}
