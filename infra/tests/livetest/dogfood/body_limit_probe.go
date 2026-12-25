// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ProbeBodySize posts n bytes to the probe app's /size and returns how many reached it.
func ProbeBodySize(ctx context.Context, client *http.Client, appURL string, n int) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(appURL, "/")+"/size", bytes.NewReader(make([]byte, n)))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("POST /size with %d bytes answered HTTP %d: %s", n, resp.StatusCode, truncate(string(raw), 200))
	}
	var answer struct {
		Bytes *int `json:"bytes"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil || answer.Bytes == nil {
		return 0, fmt.Errorf("POST /size: no bytes in the answer %q", truncate(string(raw), 200))
	}
	return *answer.Bytes, nil
}

// ProbeOversizedBody announces a body of claimed bytes to appPath on the app's host, sends it
// while it waits for the answer, and returns the status the edge answers. Traefik refuses a body
// over its cap on the Content-Length, before reading it, and the probe stops sending once the
// answer arrives. A hop in front of Traefik may read the whole body before it passes the
// request on (staging's emulated load balancer does), and then the refusal comes after the last
// byte, so the probe sends all of it, as a real client does. The connection is closed after the
// answer. tlsConfig nil uses the system roots.
func ProbeOversizedBody(ctx context.Context, appURL, appPath string, claimed int64, tlsConfig *tls.Config) (int, error) {
	u, err := url.Parse(appURL)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", appURL, err)
	}
	if u.Scheme != "https" {
		return 0, fmt.Errorf("%s: the probe speaks HTTPS only", appURL)
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "443")
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if tlsConfig != nil {
		cfg = tlsConfig.Clone()
	}
	if cfg.ServerName == "" && net.ParseIP(u.Hostname()) == nil {
		cfg.ServerName = u.Hostname()
	}
	// HTTP/1.1: the announced length is a header the edge reads before the body.
	cfg.NextProtos = []string{"http/1.1"}
	dialer := &tls.Dialer{Config: cfg, NetDialer: &net.Dialer{Timeout: 15 * time.Second}}
	conn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return 0, fmt.Errorf("dial %s: %w", host, err)
	}
	defer conn.Close()
	deadline := time.Now().Add(30 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)

	head := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/octet-stream\r\nContent-Length: %d\r\n\r\n",
		appPath, u.Host, claimed)
	if _, err := io.WriteString(conn, head); err != nil {
		return 0, fmt.Errorf("send the request head: %w", err)
	}
	// The body goes out while the answer is read. A write error once the edge has answered and
	// closed is expected and not the result; closing the connection ends the writer.
	written := make(chan struct{})
	go func() {
		defer close(written)
		chunk := make([]byte, 256<<10)
		for left := claimed; left > 0; left -= int64(len(chunk)) {
			if left < int64(len(chunk)) {
				chunk = chunk[:left]
			}
			if _, err := conn.Write(chunk); err != nil {
				return
			}
		}
	}()
	defer func() {
		_ = conn.Close()
		<-written
	}()

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return 0, fmt.Errorf("read the edge's answer to %s bytes announced: %w", strconv.FormatInt(claimed, 10), err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// StreamTiming is when the events of the probe app's /stream reached the client, counted from
// the request.
type StreamTiming struct {
	First  time.Duration
	Last   time.Duration
	Events int
}

// ProbeStream reads the probe app's /stream to its end.
func ProbeStream(ctx context.Context, client *http.Client, appURL string, events int, gap time.Duration) (StreamTiming, error) {
	target := fmt.Sprintf("%s/stream?events=%d&gap_ms=%d", strings.TrimRight(appURL, "/"), events, gap.Milliseconds())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return StreamTiming{}, err
	}
	req.Header.Set("Accept", "text/event-stream")
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return StreamTiming{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return StreamTiming{}, fmt.Errorf("GET /stream answered HTTP %d: %s", resp.StatusCode, truncate(string(raw), 200))
	}
	var timing StreamTiming
	lines := bufio.NewScanner(resp.Body)
	for lines.Scan() {
		if !strings.HasPrefix(lines.Text(), "data: ") {
			continue
		}
		at := time.Since(start)
		if timing.Events == 0 {
			timing.First = at
		}
		timing.Last = at
		timing.Events++
	}
	if err := lines.Err(); err != nil {
		return timing, fmt.Errorf("read /stream after %d events: %w", timing.Events, err)
	}
	return timing, nil
}

// BodyLimit is what the journey reads of an app's body-limit Middleware on its cell.
type BodyLimit struct {
	MaxRequestBodyBytes   int64 `json:"maxRequestBodyBytes"`
	DisableResponseBuffer bool  `json:"disableResponseBuffer"`
	DisableRequestBuffer  bool  `json:"disableRequestBuffer"`
}

// AppBodyLimit reads the Middleware <app>-body-limit in namespace from the first cell that has
// it, as the cell stored it: a field the cell's CRD does not know is not there.
func AppBodyLimit(ctx context.Context, kubectl Kubectl, cells []string, namespace, app string) (BodyLimit, string, error) {
	name := app + "-body-limit"
	var misses []string
	for _, cell := range cells {
		out, err := kubectl(ctx, "--context", cell, "-n", namespace, "get", "middlewares.traefik.io", name, "-o", "json")
		if err != nil {
			misses = append(misses, cell+": "+truncate(err.Error(), 200))
			continue
		}
		var mw struct {
			Spec struct {
				Buffering BodyLimit `json:"buffering"`
			} `json:"spec"`
		}
		if err := json.Unmarshal([]byte(out), &mw); err != nil {
			return BodyLimit{}, cell, fmt.Errorf("Middleware %s in %s on %s: %w", name, namespace, cell, err)
		}
		return mw.Spec.Buffering, cell, nil
	}
	return BodyLimit{}, "", fmt.Errorf("no cell has Middleware %s in %s: %s", name, namespace, strings.Join(misses, "; "))
}
