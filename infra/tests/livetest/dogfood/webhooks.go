// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The building blocks of the webhooks journey (journey_webhooks_live_test.go). Nothing here
// is tied to Ginkgo, so webhooks_test.go covers it without staging.

// WebhookSignatureHeader is the header loop-console signs a delivery with:
// "t=<unix seconds>,v1=<hex HMAC-SHA256 of "<t>.<body>" keyed with the webhook's secret>"
// (loop-console internal/memory_webhook_worker/signing.go, which the workspace webhook
// worker reuses).
const WebhookSignatureHeader = "X-LoopScale-Signature"

// VerifyWebhookSignature checks a signature header against the raw body of a delivery, the
// way a receiver does: the HMAC must match and the timestamp must be within tolerance of now.
func VerifyWebhookSignature(secret, header string, body []byte, now time.Time, tolerance time.Duration) error {
	var timestamp, signature string
	for _, part := range strings.Split(header, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch key {
		case "t":
			timestamp = value
		case "v1":
			signature = value
		}
	}
	if timestamp == "" || signature == "" {
		return fmt.Errorf("the signature header %q has no t= or no v1= part", header)
	}
	unix, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return fmt.Errorf("the signature timestamp %q is not a number", timestamp)
	}
	if skew := now.Sub(time.Unix(unix, 0)); skew > tolerance || skew < -tolerance {
		return fmt.Errorf("the signature timestamp is %s away from now, more than %s", skew.Round(time.Second), tolerance)
	}
	got, err := hex.DecodeString(signature)
	if err != nil {
		return fmt.Errorf("the v1 signature is not hex")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "."))
	mac.Write(body)
	if !hmac.Equal(got, mac.Sum(nil)) {
		return fmt.Errorf("the v1 signature does not match the HMAC-SHA256 of the body with the webhook's secret")
	}
	return nil
}

// ReceivedWebhook is the line the probe app (fixtures/env-probe, POST /hook) logs for a
// delivery.
type ReceivedWebhook struct {
	Msg            string `json:"msg"`
	Marker         string `json:"marker"`
	Event          string `json:"event"`
	Signature      string `json:"signature"`
	IdempotencyKey string `json:"idempotency_key"`
	BodyB64        string `json:"body_b64"`
}

// Body is the delivery's body, byte for byte.
func (r ReceivedWebhook) Body() ([]byte, error) {
	return base64.StdEncoding.DecodeString(r.BodyB64)
}

// ParseReceivedWebhook reads a log line of the probe app; ok is false for any other line.
func ParseReceivedWebhook(line string) (ReceivedWebhook, bool) {
	var received ReceivedWebhook
	if err := json.Unmarshal([]byte(line), &received); err != nil || received.Msg != "webhook" {
		return ReceivedWebhook{}, false
	}
	return received, true
}

// StreamLogLines reads a server-sent event stream of runtime logs and returns the app lines
// (the "line" field of each event) for which keep is true, until the stream or ctx ends.
func StreamLogLines(ctx context.Context, stream io.Reader, keep func(string) bool) ([]string, error) {
	var lines []string
	scanner := bufio.NewScanner(stream)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scanner.Scan() {
		data, ok := strings.CutPrefix(scanner.Text(), "data:")
		if !ok {
			continue
		}
		var event struct {
			Line string `json:"line"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(data)), &event) != nil {
			continue
		}
		if keep(event.Line) {
			lines = append(lines, event.Line)
		}
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		return lines, fmt.Errorf("read the event stream: %w", err)
	}
	return lines, nil
}

// LogLines opens the runtime log stream of a project and returns the lines for which keep is
// true that arrived before ctx ended or the server closed the stream. The stream reads the
// log store, so it also has the lines of pods a rollout already replaced.
func (e *Engine) LogLines(ctx context.Context, project, environment, since string, keep func(string) bool) ([]string, error) {
	path := "/api/v1/projects/" + url.PathEscape(project) + "/logs/stream?env=" + url.QueryEscape(environment) + "&since=" + url.QueryEscape(since)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+e.token)
	streaming := &http.Client{Transport: e.client.Transport}
	resp, err := streaming.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil
		}
		return nil, fmt.Errorf("GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return nil, fmt.Errorf("GET %s answered HTTP %d: %s", path, resp.StatusCode, truncate(string(raw), 400))
	}
	return StreamLogLines(ctx, resp.Body, keep)
}
