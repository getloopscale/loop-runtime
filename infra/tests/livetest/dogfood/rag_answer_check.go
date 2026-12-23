// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"fmt"
	"strings"
)

// documentOnlyWord is the part of the journey's code name no model knows without the
// document: the code name is documentOnlyWord followed by a random suffix.
const documentOnlyWord = "Quillfeather"

// checkRAGAnswer holds a completed answer of POST /v1/answers to what the platform owes: a
// retrieved chunk of the document holds the whole code name, and a citation of the answer
// (extracted by looprag from a marker the answer text emitted) names that chunk. Both are
// exact. The answer must also name documentOnlyWord. Whether the model copies the random
// suffix character by character measures the model, not the platform, and is not checked:
// it wrote Quillfeather2C7 for Quillfeather2C7E once in 24 validations (#1224).
func checkRAGAnswer(out map[string]any, documentID, codeName string) error {
	holding := map[string]bool{}
	chunks, _ := out["retrieved_chunks"].([]any)
	for _, c := range chunks {
		m, _ := c.(map[string]any)
		id, _ := m["id"].(string)
		doc, _ := m["document_id"].(string)
		text, _ := m["text"].(string)
		if id != "" && doc == documentID && strings.Contains(text, codeName) {
			holding[id] = true
		}
	}
	if len(holding) == 0 {
		return fmt.Errorf("no retrieved chunk of the document %s holds the code name %s", documentID, codeName)
	}

	var cited []string
	citations, _ := out["citations"].([]any)
	for _, c := range citations {
		m, _ := c.(map[string]any)
		doc, _ := m["document_id"].(string)
		chunkID, _ := m["chunk_id"].(string)
		if doc == documentID && holding[chunkID] {
			answer, _ := out["answer"].(string)
			if !strings.Contains(strings.ToLower(answer), strings.ToLower(documentOnlyWord)) {
				return fmt.Errorf("the answer does not name %s, which only the document holds: %q", documentOnlyWord, answer)
			}
			// The marker looprag put before the chunk in the prompt is its id's last 7
			// characters, or 8 when two chunks share them (shortIdFor in looprag's
			// citations.ts), and the citation was extracted from it. The chunk id is new on
			// every run, so the marker in the text ties the answer to this run's passage.
			if !strings.Contains(answer, "["+tail(chunkID, 7)+"]") && !strings.Contains(answer, "["+tail(chunkID, 8)+"]") {
				return fmt.Errorf("the answer text carries no marker of the cited chunk %s: %q", chunkID, answer)
			}
			return nil
		}
		cited = append(cited, doc+"/"+chunkID)
	}
	return fmt.Errorf("the answer cites %v, none of them the chunk of %s holding the code name", cited, documentID)
}

// tail is the last n bytes of s, or s when it is shorter.
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
