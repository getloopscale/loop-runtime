// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package clusterrenameguard

import (
	"bytes"
	"errors"
	"go/scanner"
	"go/token"
	"io"
	"path"
	"strings"

	"gopkg.in/yaml.v3"
)

// Comments are documentation, and no gate reads documentation. An occurrence
// whose token appears only inside a comment is therefore not asserted.
//
// The decision is made by the language's own parser over the captured line,
// never by guessing at comment syntax: the Go tokenizer for .go, the YAML
// parser (which also reads JSON) for .yaml, .yml and .json. When the parser
// cannot read the line on its own, or the file type has no parser here, the
// occurrence is treated as code and asserted, so an unproven comment is never
// skipped.

// inCommentOnly reports whether every appearance of token in the captured line
// is inside a comment. The match ignores case, as the rename inventory did
// ("HashiCorp Vault" is an occurrence of vault).
func inCommentOnly(filePath, content, tok string) bool {
	switch path.Ext(filePath) {
	case ".go":
		return goCommentOnly(content, tok)
	case ".yaml", ".yml", ".json":
		return yamlCommentOnly(content, tok)
	default:
		return false
	}
}

// goCommentOnly tokenizes the line with comments dropped and looks for tok in
// what is left. A line the tokenizer cannot read (a fragment of a raw string,
// say) still yields its tokens, and any of them carrying tok counts as code.
func goCommentOnly(content, tok string) bool {
	src := []byte(content)
	fset := token.NewFileSet()
	file := fset.AddFile("line.go", fset.Base(), len(src))
	var s scanner.Scanner
	s.Init(file, src, func(token.Position, string) {}, 0)
	for {
		_, t, lit := s.Scan()
		if t == token.EOF {
			return true
		}
		if containsFold(lit, tok) {
			return false
		}
	}
}

// yamlCommentOnly parses the line as YAML and looks for tok in its keys and
// scalar values. A line that does not parse on its own counts as code.
func yamlCommentOnly(content, tok string) bool {
	dec := yaml.NewDecoder(bytes.NewReader([]byte(strings.TrimSpace(content))))
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return true
		}
		if err != nil {
			return false
		}
		if scalarContains(&doc, tok) {
			return false
		}
	}
}

func scalarContains(n *yaml.Node, tok string) bool {
	if n.Kind == yaml.ScalarNode && containsFold(n.Value, tok) {
		return true
	}
	for _, c := range n.Content {
		if scalarContains(c, tok) {
			return true
		}
	}
	return false
}

func containsFold(s, sub string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
}
