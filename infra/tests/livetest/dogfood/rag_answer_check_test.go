// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The answers below were recorded from looprag; the first is the one the validation of
// 741193f71 failed on (#1224).
const (
	recordedDocumentID = "doc_fb31894cd7mrsjl0lfj2dv3k"
	recordedCodeName   = "Quillfeather2C7E"
)

func recordedAnswer(t *testing.T, name string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out
}

// The model wrote Quillfeather2C7 for Quillfeather2C7E, and looprag retrieved the chunk
// holding the code name and the answer cited that chunk. The platform did its part, and
// the copy of a random suffix measures the model: the answer passes.
func TestARAGAnswerThatCitesThePassageWithTheCodeNamePasses(t *testing.T) {
	out := recordedAnswer(t, "rag_answer_short_code_name.json")
	if err := checkRAGAnswer(out, recordedDocumentID, recordedCodeName); err != nil {
		t.Errorf("the recorded answer of 741193f71 was refused: %v", err)
	}
}

// An answer that carries the whole code name and cites the document, but cites a chunk that
// does not hold the code name, points at the wrong passage: it is refused.
func TestARAGAnswerThatCitesAnotherPassageFails(t *testing.T) {
	out := recordedAnswer(t, "rag_answer_cites_another_chunk.json")
	if err := checkRAGAnswer(out, recordedDocumentID, recordedCodeName); err == nil {
		t.Error("an answer citing a chunk without the code name was accepted")
	}
}

// An answer that names the document-only word nowhere did not use the document.
func TestARAGAnswerWithoutTheDocumentWordFails(t *testing.T) {
	out := recordedAnswer(t, "rag_answer_short_code_name.json")
	out["answer"] = "I do not know the code name of that project [vbggxq8]."
	if err := checkRAGAnswer(out, recordedDocumentID, recordedCodeName); err == nil {
		t.Error("an answer without Quillfeather was accepted")
	}
}

// No retrieved chunk of the document holds the code name: retrieval failed, whatever the
// answer says.
func TestARAGAnswerWithoutTheRetrievedPassageFails(t *testing.T) {
	out := recordedAnswer(t, "rag_answer_short_code_name.json")
	chunks := out["retrieved_chunks"].([]any)
	chunks[0].(map[string]any)["text"] = "Release notes with no code name."
	out["answer"] = "The code name is Quillfeather2C7E [vbggxq8]."
	if err := checkRAGAnswer(out, recordedDocumentID, recordedCodeName); err == nil {
		t.Error("an answer whose retrieved chunks hold no code name was accepted")
	}
}
