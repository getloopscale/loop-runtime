// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// ErrPreflightRefused: a browser would not send the upload.
var ErrPreflightRefused = errors.New("the preflight does not allow the upload")

// BrowserUpload sends content to a presigned URL the way a page of origin does. The URL is of
// another origin, so a browser asks with a preflight first, sends nothing when it is refused,
// and hides the answer of a PUT that does not name the page's origin. An HTTP client does none
// of that on its own, and would report as working an upload every browser refuses.
func BrowserUpload(ctx context.Context, client *http.Client, target, origin, contentType, content string) error {
	if err := PreflightUpload(ctx, client, target, origin); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, strings.NewReader(content))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	// What Chrome adds. The emulator refuses these headers, so without them this passed while
	// every browser got a 403 (#314).
	req.Header.Set("Origin", origin)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the presigned PUT answered %d", resp.StatusCode)
	}
	if !allowsOrigin(resp.Header, origin) {
		return fmt.Errorf("the presigned PUT allows the origin %q, not %s", resp.Header.Get("Access-Control-Allow-Origin"), origin)
	}
	return nil
}

// PreflightUpload asks target whether a page of origin may PUT a file there,
// and returns ErrPreflightRefused when a browser would take the answer for a no.
func PreflightUpload(ctx context.Context, client *http.Client, target, origin string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodOptions, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Origin", origin)
	req.Header.Set("Access-Control-Request-Method", http.MethodPut)
	req.Header.Set("Access-Control-Request-Headers", "content-type")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	methods, headers := resp.Header.Get("Access-Control-Allow-Methods"), resp.Header.Get("Access-Control-Allow-Headers")
	if resp.StatusCode/100 != 2 || !allowsOrigin(resp.Header, origin) || !lists(methods, http.MethodPut) || !lists(headers, "content-type") {
		return fmt.Errorf("%w: a page of %s got HTTP %d, origin %q, methods %q, headers %q", ErrPreflightRefused,
			origin, resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"), methods, headers)
	}
	return nil
}

func allowsOrigin(header http.Header, origin string) bool {
	allowed := header.Get("Access-Control-Allow-Origin")
	return allowed == origin || allowed == "*"
}

// lists reports whether a comma separated header value has name or the wildcard.
func lists(value, name string) bool {
	return slices.ContainsFunc(strings.Split(value, ","), func(item string) bool {
		item = strings.TrimSpace(item)
		return item == "*" || strings.EqualFold(item, name)
	})
}
