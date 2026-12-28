// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"io"
	"net/http"
	"strings"
)

// argoCDAnswer is the status and the start of the body Argo CD answered.
type argoCDAnswer struct {
	status int
	body   string
}

func argoCDCall(ctx context.Context, client *http.Client, method, url, token, body string) (argoCDAnswer, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	if err != nil {
		return argoCDAnswer{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return argoCDAnswer{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return argoCDAnswer{status: resp.StatusCode, body: string(raw)}, nil
}
