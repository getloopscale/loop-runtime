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
	recordedChunkID    = "chk_aac0v8g05i6qjr7xlvbggxq8"
	recordedCodeName   = "Quillfeather2C7E"
	secondChunkID      = "chk_secondchunk00000000000"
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

func chunkAt(out map[string]any, i int) map[string]any {
	return out["retrieved_chunks"].([]any)[i].(map[string]any)
}

func cite(out map[string]any, documentID, chunkID string) {
	out["citations"] = []any{map[string]any{"document_id": documentID, "chunk_id": chunkID}}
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

// With two retrieved chunks of the document, an answer citing the one that holds the code
// name passes, and the same answer citing the other one, which the old check accepted, fails.
func TestARAGAnswerMustCiteThePassageThatHoldsTheCodeName(t *testing.T) {
	out := recordedAnswer(t, "rag_answer_cites_another_chunk.json")
	if err := checkRAGAnswer(out, recordedDocumentID, recordedCodeName); err == nil {
		t.Error("an answer citing a chunk without the code name was accepted")
	}

	cite(out, recordedDocumentID, recordedChunkID)
	out["answer"] = "The code name of the validation project kb2c7eeb6abd9e is Quillfeather2C7E [vbggxq8]."
	if err := checkRAGAnswer(out, recordedDocumentID, recordedCodeName); err != nil {
		t.Errorf("the same two chunks, citing the one with the code name, were refused: %v", err)
	}
}

// Each thing the platform owes is checked on its own: a change that breaks one is refused
// even when everything else in the recorded answer stays right.
func TestARAGAnswerRefusesEachBrokenPart(t *testing.T) {
	for name, breakIt := range map[string]func(map[string]any){
		"the retrieved chunk holds no code name": func(out map[string]any) {
			chunkAt(out, 0)["text"] = "Release notes with no code name."
		},
		"the retrieved chunk holds a shorter code name": func(out map[string]any) {
			chunkAt(out, 0)["text"] = "The project is code-named Quillfeather2C7."
		},
		"the chunk with the code name belongs to another document": func(out map[string]any) {
			chunkAt(out, 0)["document_id"] = "doc_another0000000000000000"
		},
		"the citation names the chunk under another document": func(out map[string]any) {
			cite(out, "doc_another0000000000000000", recordedChunkID)
		},
		"the answer cites nothing": func(out map[string]any) {
			out["citations"] = []any{}
		},
		"the answer does not name Quillfeather": func(out map[string]any) {
			out["answer"] = "I do not know the code name of that project [vbggxq8]."
		},
		"the answer text carries another run's marker": func(out map[string]any) {
			out["answer"] = "The code name of the validation project is QuillfeatherFFFF [zzzzzzz]."
		},
	} {
		t.Run(name, func(t *testing.T) {
			out := recordedAnswer(t, "rag_answer_short_code_name.json")
			breakIt(out)
			if err := checkRAGAnswer(out, recordedDocumentID, recordedCodeName); err == nil {
				t.Error("accepted")
			}
		})
	}
}
