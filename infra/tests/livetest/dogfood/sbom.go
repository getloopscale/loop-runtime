// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// AppSBOM is one app of GET /api/v1/builds/{id}/sbom.
type AppSBOM struct {
	AppName        string `json:"app_name"`
	Status         string `json:"sbom_status"`
	Failure        string `json:"sbom_failure"`
	Format         string `json:"sbom_format"`
	ComponentCount int    `json:"component_count"`
	DownloadPath   string `json:"download_path"`
}

// BuildSBOMs reads the SBOM of each app of a build.
func (e *Engine) BuildSBOMs(ctx context.Context, buildID string) ([]AppSBOM, error) {
	var out struct {
		Apps []AppSBOM `json:"apps"`
	}
	err := e.json(ctx, http.MethodGet, "/api/v1/builds/"+url.PathEscape(buildID)+"/sbom", nil, nil, &out)
	return out.Apps, err
}

// SBOMOfApp is app's entry among sboms.
func SBOMOfApp(sboms []AppSBOM, app string) (AppSBOM, bool) {
	for _, s := range sboms {
		if s.AppName == app {
			return s, true
		}
	}
	return AppSBOM{}, false
}

// CycloneDX is the part of a CycloneDX document the journeys read.
type CycloneDX struct {
	BOMFormat  string            `json:"bomFormat"`
	Components []json.RawMessage `json:"components"`
}

// DownloadSBOM downloads the SBOM at path, an app's download_path.
func (e *Engine) DownloadSBOM(ctx context.Context, path string) (CycloneDX, error) {
	if !strings.HasPrefix(path, "/api/v1/builds/") {
		return CycloneDX{}, fmt.Errorf("download path %q is not a path of the builds API", path)
	}
	var bom CycloneDX
	err := e.do(ctx, http.MethodGet, path, nil, nil, &bom)
	return bom, err
}
