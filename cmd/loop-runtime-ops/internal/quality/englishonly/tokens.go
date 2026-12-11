// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package englishonly

import (
	"bytes"
	"errors"
	"go/scanner"
	"go/token"
	"io"
	"path"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Comments are documentation, and no gate reads documentation. So the gate
// reads only text a parser proves is not a comment:
//
//   - Go: string and character literals and identifiers, from the Go
//     tokenizer, which drops comments before they reach the gate;
//   - YAML and JSON: keys and scalar values, from the YAML parser, which keeps
//     comments in fields this gate never reads.
//
// Every other file type has no tokenizer here, so only its path is judged.
// A YAML file the parser refuses (a Helm template, for one) is counted in
// Report.Unparsed and its content is not read: guessing which of its lines are
// comments is exactly what this gate must not do.

// scanFile returns the prose and identifier findings of one file, how many
// tokens a registered exemption kept, and whether the content could be read.
func scanFile(rel string, data []byte) (findings []Finding, exempted int, parsed bool) {
	if reason, ok := exemptFiles[rel]; ok && reason != "" {
		return nil, 1, true
	}
	switch path.Ext(rel) {
	case ".go":
		f, e := scanGo(rel, data)
		return f, e, true
	case ".yaml", ".yml", ".json":
		return scanYAML(rel, data)
	default:
		return nil, 0, true
	}
}

// scanGo judges every string literal as prose and every identifier as a name.
func scanGo(rel string, data []byte) ([]Finding, int) {
	fset := token.NewFileSet()
	file := fset.AddFile(rel, fset.Base(), len(data))
	var s scanner.Scanner
	// Mode 0 drops comments. A nil error handler: a file the tokenizer cannot
	// fully read still yields the tokens it could; compiling it is another
	// gate's job.
	s.Init(file, data, nil, 0)
	type seenKey struct {
		line int
		name string
	}
	seen := map[seenKey]bool{}
	var findings []Finding
	exempted := 0
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			return findings, exempted
		}
		line := fset.Position(pos).Line
		switch tok {
		case token.IDENT:
			key := seenKey{line, lit}
			if seen[key] {
				continue
			}
			seen[key] = true
			if words := portugueseNameWords(lit); len(words) > 0 {
				if exemptIdentifiers[rel+"#"+lit] != "" {
					exempted++
					continue
				}
				findings = append(findings, Finding{Path: rel, Line: line, Kind: KindPortugueseIdentifier, Evidence: words, Text: lit})
			}
		case token.STRING, token.CHAR:
			value, err := strconv.Unquote(lit)
			if err != nil {
				value = lit
			}
			findings = append(findings, proseFindings(rel, line, value)...)
		}
	}
}

// scanYAML judges every key and scalar value of every document in the file.
func scanYAML(rel string, data []byte) ([]Finding, int, bool) {
	capture, isCapture := verbatimCaptures[rel]
	var findings []Finding
	exempted := 0
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		switch n.Kind {
		case yaml.ScalarNode:
			findings = append(findings, proseFindings(rel, n.Line, n.Value)...)
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				k, v := n.Content[i], n.Content[i+1]
				walk(k)
				if isCapture && v.Kind == yaml.ScalarNode && contains(capture.keys, k.Value) {
					exempted++
					continue
				}
				walk(v)
			}
		default:
			for _, c := range n.Content {
				walk(c)
			}
		}
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return findings, exempted, true
		}
		if err != nil {
			return nil, 0, false
		}
		walk(&doc)
	}
}

// proseFindings classifies each line of a token's text; line is where the
// token starts.
func proseFindings(rel string, line int, text string) []Finding {
	var findings []Finding
	for i, l := range strings.Split(text, "\n") {
		if v := Classify(l); v.Portuguese {
			findings = append(findings, Finding{Path: rel, Line: line + i, Kind: KindPortuguese, Evidence: v.Evidence, Text: strings.TrimSpace(l)})
		}
	}
	return findings
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
