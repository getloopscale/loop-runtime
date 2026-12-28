// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// argoCDMaxBody bounds what argoCDCall reads of an answer. The Application list grows with
// every tenant of the day, about 4 KiB each, and passed 64 KiB on staging (#1835); 16 MiB is
// thousands of Applications. A longer body is an error, never a body cut short.
const argoCDMaxBody = 16 << 20

// argoCDAnswer is the status and the body Argo CD answered.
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
	raw, err := io.ReadAll(io.LimitReader(resp.Body, argoCDMaxBody+1))
	if err != nil {
		return argoCDAnswer{}, fmt.Errorf("%s %s: read the answer: %w", method, url, err)
	}
	if len(raw) > argoCDMaxBody {
		return argoCDAnswer{}, fmt.Errorf("%s %s: the answer is longer than %d bytes", method, url, argoCDMaxBody)
	}
	return argoCDAnswer{status: resp.StatusCode, body: string(raw)}, nil
}
