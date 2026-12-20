// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"fmt"
	"strings"
)

// S3OriginEnv says what serves LOOP_RUNTIME_DOGFOOD_S3_HOST: "emulator-edge" for staging's
// Caddy in front of the AWS emulator, which answers every AWS API on one port, and
// "amazon-s3" for Amazon S3.
const S3OriginEnv = "LOOP_RUNTIME_DOGFOOD_S3_ORIGIN"

// foreignTargetAnswer is what a presigned GET of a workspace file gets when it also carries
// X-Amz-Target with another AWS API. Body is the whole body when WholeBody is set, otherwise
// a part of it.
type foreignTargetAnswer struct {
	Status    int
	Body      string
	WholeBody bool
}

// foreignTargetAnswerFor is that answer where origin serves the S3 host. Neither answer is
// another API's: the emulator, behind an edge that checks only the path and the query,
// must route the request by its path and serve the file, and Amazon S3 refuses an x-amz-*
// header the URL does not sign, before anything else.
func foreignTargetAnswerFor(origin, content string) (foreignTargetAnswer, error) {
	switch origin {
	case "emulator-edge":
		return foreignTargetAnswer{Status: 200, Body: content, WholeBody: true}, nil
	case "amazon-s3":
		return foreignTargetAnswer{Status: 403, Body: "<HeadersNotSigned>x-amz-target</HeadersNotSigned>"}, nil
	}
	return foreignTargetAnswer{}, fmt.Errorf("%s is %q: it must be emulator-edge or amazon-s3", S3OriginEnv, origin)
}

// match says how an answer differs from a, or nothing when it does not.
func (a foreignTargetAnswer) match(status int, body string) error {
	if status != a.Status {
		return fmt.Errorf("answered %d, want %d: %s", status, a.Status, body)
	}
	if a.WholeBody && body != a.Body || !a.WholeBody && !strings.Contains(body, a.Body) {
		return fmt.Errorf("answered %d with %q, want %q", status, body, a.Body)
	}
	return nil
}
