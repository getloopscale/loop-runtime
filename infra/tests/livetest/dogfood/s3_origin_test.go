// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import "testing"

func TestAPresignedGetWithAnotherAPITargetGetsTheAnswerOfWhatServesTheS3Host(t *testing.T) {
	const content = "the file\n"
	for _, c := range []struct {
		origin string
		want   foreignTargetAnswer
	}{
		{"emulator-edge", foreignTargetAnswer{Status: 200, Body: content, WholeBody: true}},
		{"amazon-s3", foreignTargetAnswer{Status: 403, Body: "<HeadersNotSigned>x-amz-target</HeadersNotSigned>"}},
	} {
		got, err := foreignTargetAnswerFor(c.origin, content)
		if err != nil {
			t.Fatalf("%s: %v", c.origin, err)
		}
		if got != c.want {
			t.Errorf("%s: %+v, want %+v", c.origin, got, c.want)
		}
	}
	for _, origin := range []string{"", "minio"} {
		if _, err := foreignTargetAnswerFor(origin, content); err == nil {
			t.Errorf("an environment whose S3 host is %q was accepted", origin)
		}
	}
}

func TestAForeignTargetAnswerMatchesOnlyItsStatusAndBody(t *testing.T) {
	file := foreignTargetAnswer{Status: 200, Body: "the file\n", WholeBody: true}
	refusal := foreignTargetAnswer{Status: 403, Body: "<HeadersNotSigned>x-amz-target</HeadersNotSigned>"}
	s3Refusal := `<Error><Code>AccessDenied</Code><Message>There were headers present in the request which were not signed</Message><HeadersNotSigned>x-amz-target</HeadersNotSigned></Error>`
	for _, c := range []struct {
		name   string
		want   foreignTargetAnswer
		status int
		body   string
		ok     bool
	}{
		{"the file", file, 200, "the file\n", true},
		{"the file with more", file, 200, "the file\n{\"SecretList\":[]}", false},
		{"a Secrets Manager answer", file, 200, `{"SecretList":[]}`, false},
		{"S3's refusal of the unsigned header", refusal, 403, s3Refusal, true},
		{"another refusal", refusal, 403, `<Error><Code>SignatureDoesNotMatch</Code></Error>`, false},
		{"the header served", refusal, 200, "the file\n", false},
	} {
		if err := c.want.match(c.status, c.body); (err == nil) != c.ok {
			t.Errorf("%s: match = %v, want ok %v", c.name, err, c.ok)
		}
	}
}
