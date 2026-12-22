// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcehttp

import (
	"encoding/json"
	"strings"
	"testing"
)

// The CLI refuses to start a build when the upload's answer lacks
// source_digest (64 hex characters) or source_size (a number): that is how it
// tells an API from before source archives. The answer keeps both names, and
// keeps them even for an empty archive.
func TestTheUploadAnswerNamesTheDigestAndSizeTheCLIChecks(t *testing.T) {
	for _, size := range []int64{0, 1234} {
		raw, err := json.Marshal(SourceUploadResponse{CommitSHA: "ch-x", SourceDigest: strings.Repeat("d", 64), SourceSize: size, Apps: []string{"web"}})
		if err != nil {
			t.Fatal(err)
		}
		var answer map[string]any
		if err := json.Unmarshal(raw, &answer); err != nil {
			t.Fatal(err)
		}
		if digest, ok := answer["source_digest"].(string); !ok || len(digest) != 64 {
			t.Errorf("source_digest = %#v in %s", answer["source_digest"], raw)
		}
		if _, ok := answer["source_size"].(float64); !ok {
			t.Errorf("source_size = %#v in %s, want a number", answer["source_size"], raw)
		}
	}
}
