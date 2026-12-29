// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"strings"
	"testing"
)

// A workspace file goes from the browser to the bucket, and back, through a URL loopstore
// presigns. On staging the bucket lives in the emulator, which answers every AWS API on
// one port (Secrets Manager and STS included) and serves a presigned request without
// asking any policy. The edge's S3 site is therefore the only filter between the internet
// and those APIs. infra/tests/livetest/dogfood/journey_s3_edge_live_test.go proves its
// refusals on every deploy; these tests keep its shape in the files.

// stagingEdgeS3Site returns the site block of the S3 host in the Caddyfile.
func stagingEdgeS3Site(t *testing.T) string {
	t.Helper()
	caddyfile := readRepoFile(t, "infra", "staging", "edge", "Caddyfile")
	start := strings.Index(caddyfile, "\n{$EDGE_S3_HOST} {\n")
	if start < 0 {
		t.Fatal("the Caddyfile has no site for {$EDGE_S3_HOST}")
	}
	end := strings.Index(caddyfile[start+1:], "\n}\n")
	if end < 0 {
		t.Fatal("the {$EDGE_S3_HOST} site does not close")
	}
	return caddyfile[start : start+1+end]
}

// The published skills are downloaded the same way, from the bucket loopskills presigns.
func TestTheS3SitePassesOnlyPresignedObjectRequestsOfTheTwoBuckets(t *testing.T) {
	site := stagingEdgeS3Site(t)
	matcher := site[strings.Index(site, "@presigned {"):]
	matcher = matcher[:strings.Index(matcher, "\n\t}")]
	for _, want := range []string{
		"method GET PUT HEAD",
		"path /{$EDGE_S3_BUCKET}/* /{$EDGE_S3_ARCHIVES_BUCKET}/*",
		"not header Authorization *",
		`{query.X-Amz-Signature} != ""`,
		`{query.X-Amz-Credential}.endsWith("/us-east-1/s3/aws4_request")`,
	} {
		if !strings.Contains(matcher, want) {
			t.Errorf("the @presigned matcher lacks %q:\n%s", want, matcher)
		}
	}
	if !regexp.MustCompile(`(?s)handle @presigned \{.*reverse_proxy \{\$EDGE_ORIGIN\}`).MatchString(site) {
		t.Error("the presigned requests are not the ones passed to the emulator")
	}
	if strings.Count(site, "reverse_proxy") != 1 {
		t.Error("the S3 site passes requests to the emulator from more than one place")
	}
	if !regexp.MustCompile(`(?s)handle \{\s*respond 404\s*\}`).MatchString(site) {
		t.Error("the S3 site does not answer every other request 404 itself")
	}
}

// SigV4 signs the Host the browser sent, and the emulator checks it, so the site must
// not rewrite it as the other sites do.
func TestTheS3SiteKeepsTheHostTheURLWasSignedFor(t *testing.T) {
	site := stagingEdgeS3Site(t)
	if strings.Contains(site, "header_up Host") {
		t.Error("the S3 site rewrites Host, which the presigned URL's signature covers")
	}
	if !strings.Contains(site, "tls_server_name localhost") {
		t.Error("the S3 site does not name the emulator's certificate (localhost) for the viewer's host")
	}
}

func TestTheS3SiteAnswersThePreflightOfTheConsoleOnly(t *testing.T) {
	site := stagingEdgeS3Site(t)
	preflight := site[strings.Index(site, "@preflight {"):]
	preflight = preflight[:strings.Index(preflight, "\n\t}")]
	for _, want := range []string{"method OPTIONS", "path /{$EDGE_S3_BUCKET}/*", "header Origin {$EDGE_S3_CORS_ORIGIN}"} {
		if !strings.Contains(preflight, want) {
			t.Errorf("the @preflight matcher lacks %q", want)
		}
	}
	if strings.Contains(site, `Access-Control-Allow-Origin *`) || strings.Contains(site, `Access-Control-Allow-Origin "*"`) {
		t.Error("the S3 site allows every origin")
	}
	if !regexp.MustCompile(`(?s)handle @preflight \{.*respond 204`).MatchString(site) {
		t.Error("the preflight is not answered by the edge: the emulator answers OPTIONS 501")
	}
}

// Workspace files are customer content, which is served from the content zone.
func TestTheEdgeTaskWritesTheS3SiteUnderTheContentZone(t *testing.T) {
	tasks := readRepoFile(t, "taskfiles", "staging.yml")
	if !regexp.MustCompile(`(?m)^\s+EDGE_S3_HOST: s3\.staging\.getloopscale\.app$`).MatchString(tasks) {
		t.Error("taskfiles/staging.yml does not set EDGE_S3_HOST: s3.staging.getloopscale.app")
	}
	if !regexp.MustCompile(`(?m)^\s+EDGE_S3_CORS_ORIGIN: https://app\.staging\.getloopscale\.com$`).MatchString(tasks) {
		t.Error("taskfiles/staging.yml does not set EDGE_S3_CORS_ORIGIN to the console's origin")
	}
	task := stagingEdgeTask(t)
	for _, want := range []string{
		"EDGE_S3_HOST={{.EDGE_S3_HOST}}",
		"EDGE_S3_BUCKET=$s3_bucket",
		"EDGE_S3_ARCHIVES_BUCKET=$archives_bucket",
		"EDGE_S3_CORS_ORIGIN={{.EDGE_S3_CORS_ORIGIN}}",
		"{{.EDGE_HOSTS}},{{.EDGE_S3_HOST}}",
	} {
		if !strings.Contains(task, want) {
			t.Errorf("the edge task lacks %q", want)
		}
	}
}

func TestStagingValidateSelectsTheS3EdgeJourney(t *testing.T) {
	script, _ := validateScript(t)
	journeys := regexp.MustCompile(`(?m)^JOURNEYS="\$\{VALIDATE_JOURNEYS:-([^}]*)\}"`).FindStringSubmatch(script)
	if journeys == nil {
		t.Fatal("infra/validate/validate.sh declares no default JOURNEYS")
	}
	selected := false
	for _, label := range strings.Split(journeys[1], "||") {
		if strings.TrimSpace(label) == "s3-edge" {
			selected = true
		}
	}
	if !selected {
		t.Errorf("JOURNEYS is %q: it does not select s3-edge, so no deploy proves the S3 host refuses the other APIs", journeys[1])
	}
	spec := readRepoFile(t, "infra", "tests", "livetest", "dogfood", "journey_s3_edge_live_test.go")
	if !regexp.MustCompile(`Label\([^)]*"s3-edge"`).MatchString(spec) {
		t.Error("journey_s3_edge_live_test.go carries no s3-edge label")
	}
	if regexp.MustCompile(`\bSkip\(`).MatchString(spec) {
		t.Error("the S3 edge journey calls Skip: a step that cannot run must fail, not pass as skipped")
	}
}

// A file a customer uploaded is served from the S3 host. Opened directly, an HTML or SVG
// file would run its scripts on that origin, so every response is sandboxed and its type
// is not sniffed. The headers are deferred (`>`), so the emulator's own cannot replace them.
func TestTheS3SiteSandboxesWhatItServes(t *testing.T) {
	site := stagingEdgeS3Site(t)
	presigned := site[strings.Index(site, "handle @presigned {"):]
	for _, want := range []string{
		`header >X-Content-Type-Options nosniff`,
		`header >Content-Security-Policy "sandbox; default-src 'none'"`,
	} {
		if !strings.Contains(presigned, want) {
			t.Errorf("the presigned handler lacks %s", want)
		}
	}
}

// A presigned PUT does not bound its body, so the edge does.
func TestTheS3SiteBoundsTheUploadBody(t *testing.T) {
	site := stagingEdgeS3Site(t)
	if !regexp.MustCompile(`(?s)handle @presigned \{.*request_body \{\s*max_size \{\$EDGE_S3_MAX_BODY\}\s*\}`).MatchString(site) {
		t.Error("the presigned handler does not bound the request body with {$EDGE_S3_MAX_BODY}")
	}
	if !regexp.MustCompile(`(?m)^\s+EDGE_S3_MAX_BODY: \d+MiB$`).MatchString(readRepoFile(t, "taskfiles", "staging.yml")) {
		t.Error("taskfiles/staging.yml does not set EDGE_S3_MAX_BODY")
	}
	if !strings.Contains(stagingEdgeTask(t), "EDGE_S3_MAX_BODY={{.EDGE_S3_MAX_BODY}}") {
		t.Error("the edge task does not write EDGE_S3_MAX_BODY into edge.env")
	}
}

// Every request to the S3 host is logged, and the presigned URL's signature and session
// token never are: for its five minutes, the URL is a credential.
func TestTheS3SiteLogsItsRequestsWithoutTheirSignature(t *testing.T) {
	site := stagingEdgeS3Site(t)
	start := strings.Index(site, "\n\tlog {")
	if start < 0 {
		t.Fatal("the S3 site does not log its requests")
	}
	block := site[start:]
	block = block[:strings.Index(block, "\n\t}\n")]
	for _, want := range []string{
		"request>uri query",
		"delete X-Amz-Signature",
		"delete X-Amz-Security-Token",
		"request>headers>Authorization delete",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("the S3 site's log does not %q:\n%s", want, block)
		}
	}
}

// The emulator refuses any request that carries Origin or Sec-Fetch-Site: cross-site, which
// is every presigned request a browser makes from the console, since the console and this
// host are different sites (#314). The site already passes nothing but presigned object
// requests of the workspace bucket, so it drops those headers before the emulator sees them.
// None of them is signed, so the signature still holds.
func TestTheS3SiteDropsTheHeadersThatMarkACrossSiteBrowserRequest(t *testing.T) {
	site := stagingEdgeS3Site(t)
	proxy := site[strings.Index(site, "handle @presigned {"):]
	proxy = proxy[strings.Index(proxy, "reverse_proxy {$EDGE_ORIGIN} {"):]
	proxy = proxy[:strings.Index(proxy, "\n\t\t}")]
	for _, header := range []string{"Origin", "Referer", "Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-Dest", "Sec-Fetch-User"} {
		if !strings.Contains(proxy, "header_up -"+header+"\n") {
			t.Errorf("the presigned proxy passes %s on to the emulator, which refuses a cross-site browser request:\n%s", header, proxy)
		}
	}
}

// The deploy gate passed while every browser upload failed, because its requests carried none of
// the headers a browser adds (#314). The upload's are tested where it is sent
// (livetest/dogfood/browser_upload_test.go); these are the download's.
func TestTheS3UploadJourneyDownloadsAsABrowserDoes(t *testing.T) {
	journey := readRepoFile(t, "infra", "tests", "livetest", "dogfood", "journey_s3_edge_upload_live_test.go")
	for _, want := range []string{
		`req.Header.Set("Sec-Fetch-Site", "cross-site")`,
		`req.Header.Set("Sec-Fetch-Mode", "navigate")`,
	} {
		if !strings.Contains(journey, want) {
			t.Errorf("the s3-edge upload journey does not send %s", want)
		}
	}
}
