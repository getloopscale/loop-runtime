// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package artifacts

import (
	"strings"
	"testing"
)

func TestFilePathAcceptsRelativePathsUnderTheArtifact(t *testing.T) {
	for _, p := range []string{"index.html", "data/sales.csv", "assets/app.v2.js", "a-b_c/d e.json"} {
		got, err := CleanFilePath(p)
		if err != nil {
			t.Errorf("CleanFilePath(%q) refused: %v", p, err)
		}
		if got != p {
			t.Errorf("CleanFilePath(%q) = %q, want it unchanged", p, got)
		}
	}
}

func TestFilePathRefusesNamesThatLeaveTheArtifact(t *testing.T) {
	for _, p := range []string{
		"", "/etc/passwd", "../index.html", "data/../../x", "data/./x.csv", "a//b",
		`data\x.csv`, "data/", ".", "..", "x\x00.html", "x\n.html", strings.Repeat("a", 257),
	} {
		if _, err := CleanFilePath(p); err == nil {
			t.Errorf("CleanFilePath(%q) accepted a path that is not a plain relative file name", p)
		}
	}
}

func TestBundleNeedsAnIndexPage(t *testing.T) {
	b := NewBundle()
	if err := b.Add("data.csv", 10); err != nil {
		t.Fatal(err)
	}
	if err := b.Complete(); err == nil {
		t.Fatal("a bundle without index.html was accepted; the artifact would have no page to open")
	}
	if err := b.Add("index.html", 10); err != nil {
		t.Fatal(err)
	}
	if err := b.Complete(); err != nil {
		t.Fatalf("a bundle with index.html was refused: %v", err)
	}
}

func TestBundleRefusesMoreThanSixteenMebibytes(t *testing.T) {
	b := NewBundle()
	if err := b.Add("index.html", MaxBundleBytes); err != nil {
		t.Fatalf("a bundle of exactly %d bytes was refused: %v", MaxBundleBytes, err)
	}
	if err := b.Add("one-more.txt", 1); err == nil {
		t.Fatal("a bundle one byte over the limit was accepted")
	}
}

func TestBundleRefusesTheSameFileTwice(t *testing.T) {
	b := NewBundle()
	if err := b.Add("index.html", 1); err != nil {
		t.Fatal(err)
	}
	if err := b.Add("index.html", 1); err == nil {
		t.Fatal("the same path was accepted twice; one upload would silently replace the other")
	}
}

func TestBundleRefusesTooManyFiles(t *testing.T) {
	b := NewBundle()
	for i := 0; i < MaxBundleFiles; i++ {
		if err := b.Add("f"+strings.Repeat("x", i%10)+string(rune('a'+i%26))+"/"+itoa(i), 0); err != nil {
			t.Fatalf("file %d refused: %v", i, err)
		}
	}
	if err := b.Add("index.html", 0); err == nil {
		t.Fatalf("file %d was accepted; the limit is %d", MaxBundleFiles+1, MaxBundleFiles)
	}
}

func TestContentTypeFollowsTheExtension(t *testing.T) {
	cases := map[string]string{
		"index.html":      "text/html; charset=utf-8",
		"data/sales.csv":  "text/csv; charset=utf-8",
		"app.js":          "text/javascript; charset=utf-8",
		"rows.json":       "application/json",
		"logo.svg":        "image/svg+xml",
		"no-extension":    "application/octet-stream",
		"weird.unknownxx": "application/octet-stream",
	}
	for p, want := range cases {
		if got := ContentType(p); got != want {
			t.Errorf("ContentType(%q) = %q, want %q", p, got, want)
		}
	}
}

func itoa(i int) string {
	const digits = "0123456789"
	if i == 0 {
		return "0"
	}
	var out []byte
	for ; i > 0; i /= 10 {
		out = append([]byte{digits[i%10]}, out...)
	}
	return string(out)
}
