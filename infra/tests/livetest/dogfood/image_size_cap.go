// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ProbeAppBundleWithBuild is ProbeAppBundle with a "build" script in the probe app's
// package.json. The canonical node Dockerfile runs it in the build stage and copies what it
// writes into the image, so a script that writes a file makes the image that much larger.
func ProbeAppBundleWithBuild(project, buildScript string) ([]byte, error) {
	bundle, err := ProbeAppBundle(project)
	if err != nil {
		return nil, err
	}
	return rewriteBundleFile(bundle, "package.json", func(raw []byte) ([]byte, error) {
		var pkg map[string]any
		if err := json.Unmarshal(raw, &pkg); err != nil {
			return nil, fmt.Errorf("parse the probe app's package.json: %w", err)
		}
		scripts, _ := pkg["scripts"].(map[string]any)
		if scripts == nil {
			scripts = map[string]any{}
		}
		scripts["build"] = buildScript
		pkg["scripts"] = scripts
		return json.MarshalIndent(pkg, "", "  ")
	})
}

// rewriteBundleFile returns bundle, a tar.gz, with the file at name replaced by what
// rewrite makes of it. A bundle without that file is an error.
func rewriteBundleFile(bundle []byte, name string, rewrite func([]byte) ([]byte, error)) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(bundle))
	if err != nil {
		return nil, fmt.Errorf("read the bundle: %w", err)
	}
	in := tar.NewReader(gz)
	var out bytes.Buffer
	zw, err := gzip.NewWriterLevel(&out, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	tw := tar.NewWriter(zw)
	found := false
	for {
		header, err := in.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read the bundle: %w", err)
		}
		data, err := io.ReadAll(in)
		if err != nil {
			return nil, fmt.Errorf("read %s from the bundle: %w", header.Name, err)
		}
		if header.Name == name {
			if data, err = rewrite(data); err != nil {
				return nil, err
			}
			header.Size = int64(len(data))
			found = true
		}
		if err := tw.WriteHeader(header); err != nil {
			return nil, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, err
		}
	}
	if !found {
		return nil, fmt.Errorf("the bundle has no %s", name)
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// IdentityID is the Kratos identity of the session the browser holds
// (GET /sessions/whoami).
func (b *Browser) IdentityID(ctx context.Context, env Env) (string, error) {
	answer, err := b.Do(ctx, http.MethodGet, env.AuthBaseURL+"/sessions/whoami", "application/json", nil, false)
	if err != nil {
		return "", err
	}
	if answer.Status != http.StatusOK {
		return "", fmt.Errorf("GET /sessions/whoami: HTTP %d", answer.Status)
	}
	identity, _ := answer.JSON()["identity"].(map[string]any)
	id, _ := identity["id"].(string)
	if id == "" {
		return "", fmt.Errorf("GET /sessions/whoami answered no identity id")
	}
	return id, nil
}

// DeleteIdentity deletes a Kratos identity through the admin API at adminURL. An identity
// already gone counts as deleted.
func DeleteIdentity(ctx context.Context, client *http.Client, adminURL, id string) error {
	target := strings.TrimRight(adminURL, "/") + "/admin/identities/" + url.PathEscape(id)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, target, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("DELETE /admin/identities/%s: %w", id, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("DELETE /admin/identities/%s: HTTP %d", id, resp.StatusCode)
	}
	return nil
}
