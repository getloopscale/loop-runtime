// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"fmt"
	"strings"
)

// checkRAGAnswer holds a completed answer of POST /v1/answers to the document it should come
// from: the answer carries the code name and cites the document.
func checkRAGAnswer(out map[string]any, documentID, codeName string) error {
	answer, _ := out["answer"].(string)
	if !strings.Contains(strings.ToLower(answer), strings.ToLower(codeName)) {
		return fmt.Errorf("the answer does not carry the code name that only the document holds: %q", answer)
	}
	citations, _ := out["citations"].([]any)
	for _, c := range citations {
		if m, ok := c.(map[string]any); ok && m["document_id"] == documentID {
			return nil
		}
	}
	return fmt.Errorf("the answer does not cite the document %s it came from", documentID)
}
