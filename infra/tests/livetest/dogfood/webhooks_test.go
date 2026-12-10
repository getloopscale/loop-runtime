// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The vector was computed outside Go: HMAC-SHA256 keyed "whsec_test" over
// `1765400000.{"event":"deploy.succeeded"}`.
const (
	vectorSecret    = "whsec_test"
	vectorBody      = `{"event":"deploy.succeeded"}`
	vectorTimestamp = 1765400000
	vectorHeader    = "t=1765400000,v1=3a63b712d9dd9cce13c498f693deac2c99e869b1020097633d9698fbf561ea4c"
)

func TestVerifyWebhookSignature_AcceptsTheSignatureOfTheBody(t *testing.T) {
	now := time.Unix(vectorTimestamp+30, 0)
	if err := VerifyWebhookSignature(vectorSecret, vectorHeader, []byte(vectorBody), now, 5*time.Minute); err != nil {
		t.Fatalf("VerifyWebhookSignature = %v; want the vector accepted", err)
	}
}

func TestVerifyWebhookSignature_RefusesAnotherSecretBodyOrAStaleTimestamp(t *testing.T) {
	now := time.Unix(vectorTimestamp, 0)
	cases := map[string]struct {
		secret, header, body string
		now                  time.Time
	}{
		"another secret":       {"whsec_other", vectorHeader, vectorBody, now},
		"a changed body":       {vectorSecret, vectorHeader, `{"event":"deploy.failed"}`, now},
		"a stale timestamp":    {vectorSecret, vectorHeader, vectorBody, now.Add(10 * time.Minute)},
		"no v1 part":           {vectorSecret, "t=1765400000", vectorBody, now},
		"a v1 that is not hex": {vectorSecret, "t=1765400000,v1=zz", vectorBody, now},
	}
	for name, c := range cases {
		if err := VerifyWebhookSignature(c.secret, c.header, []byte(c.body), c.now, 5*time.Minute); err == nil {
			t.Errorf("%s: VerifyWebhookSignature accepted it", name)
		}
	}
}

func TestParseReceivedWebhook_ReadsTheProbeAppLineAndSkipsOthers(t *testing.T) {
	line := `{"msg":"webhook","marker":"mk-1","event":"deploy.succeeded","signature":"t=1,v1=ab","idempotency_key":"delivery-wwd-1","body_b64":"eyJhIjoxfQ=="}`
	received, ok := ParseReceivedWebhook(line)
	if !ok {
		t.Fatalf("ParseReceivedWebhook did not read the webhook line")
	}
	body, err := received.Body()
	if err != nil || string(body) != `{"a":1}` {
		t.Fatalf("Body = %q, %v; want the decoded body", body, err)
	}
	if received.Marker != "mk-1" || received.Event != "deploy.succeeded" || received.IdempotencyKey != "delivery-wwd-1" {
		t.Errorf("ParseReceivedWebhook = %+v", received)
	}
	for _, other := range []string{`{"msg":"request","method":"POST","path":"/hook"}`, "not json"} {
		if _, ok := ParseReceivedWebhook(other); ok {
			t.Errorf("ParseReceivedWebhook read %q as a delivery", other)
		}
	}
}

func TestStreamLogLines_ReturnsTheAppLinesItKeeps(t *testing.T) {
	stream := "event: log\ndata: {\"line\":\"{\\\"msg\\\":\\\"listening\\\"}\"}\n\n" +
		": keepalive\n\n" +
		"event: log\ndata: {\"line\":\"{\\\"msg\\\":\\\"webhook\\\",\\\"marker\\\":\\\"mk-1\\\"}\"}\n\n"

	lines, err := StreamLogLines(context.Background(), strings.NewReader(stream), func(line string) bool {
		return strings.Contains(line, "mk-1")
	})
	if err != nil {
		t.Fatalf("StreamLogLines: %v", err)
	}
	if len(lines) != 1 || lines[0] != `{"msg":"webhook","marker":"mk-1"}` {
		t.Fatalf("StreamLogLines = %q; want the one webhook line, unescaped", lines)
	}
}
