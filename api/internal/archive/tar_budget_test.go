// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package archive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"testing"
)

// The extractor reads archives a caller sends, so what an archive may cost is
// bounded on every axis: entries of any type, bytes of each file, bytes of all
// files, and the decompressed stream itself, which also holds headers, padding
// and whatever follows the end of the tar.

func dirEntries(n int) []rawEntry {
	entries := make([]rawEntry, n)
	for i := range entries {
		entries[i] = rawEntry{hdr: tar.Header{Name: fmt.Sprintf("d%d/", i), Typeflag: tar.TypeDir, Mode: 0o755}}
	}
	return entries
}

func TestExtractCountsEveryEntryAgainstTheEntryLimit(t *testing.T) {
	data := rawTarGz(t, dirEntries(5))

	_, _, err := extract(t, data, &ExtractOpts{Limits: Limits{Entries: 3}})

	if !errors.Is(err, ErrFileCountLimit) {
		t.Fatalf("err = %v, want ErrFileCountLimit for five directories under a limit of three entries", err)
	}
}

// Headers cost bytes too: an archive of nothing but empty directories still
// expands, and its stream is bounded like its files are.
func TestExtractBoundsTheDecompressedStream(t *testing.T) {
	data := rawTarGz(t, dirEntries(20))

	_, _, err := extract(t, data, &ExtractOpts{Limits: Limits{StreamBytes: 4096}})

	if !errors.Is(err, ErrDecompressionLimit) {
		t.Fatalf("err = %v, want ErrDecompressionLimit for 20 headers past a 4 KiB stream", err)
	}
}

// What follows the end of the tar inside the gzip stream is read to verify
// the trailer, and that read is bounded by the same budget.
func TestExtractBoundsWhatFollowsTheEndOfTheTar(t *testing.T) {
	tarOnly := func() []byte {
		zr, err := gzip.NewReader(bytes.NewReader(rawTarGz(t, []rawEntry{reg("a.txt", "a")})))
		if err != nil {
			t.Fatal(err)
		}
		var plain bytes.Buffer
		if _, err := plain.ReadFrom(zr); err != nil {
			t.Fatal(err)
		}
		return plain.Bytes()
	}()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, _ = gz.Write(tarOnly)
	_, _ = gz.Write(make([]byte, 1<<20)) // a megabyte of zeros after the end of the archive
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	_, _, err := extract(t, buf.Bytes(), &ExtractOpts{Limits: Limits{StreamBytes: 64 << 10}})

	if !errors.Is(err, ErrDecompressionLimit) {
		t.Fatalf("err = %v, want ErrDecompressionLimit", err)
	}
	if _, _, err := extract(t, buf.Bytes(), nil); err != nil {
		t.Fatalf("zero padding within the default bounds was refused: %v", err)
	}
}

// gzipTrailerCases returns a valid archive with its gzip trailer (CRC-32 and
// length, the last eight bytes) damaged in the ways a stream can be: a wrong
// checksum and a cut-off end.
func gzipTrailerCases(t *testing.T) map[string][]byte {
	t.Helper()
	valid := rawTarGz(t, []rawEntry{reg("main.go", "package main\n")})
	badCRC := bytes.Clone(valid)
	badCRC[len(badCRC)-8] ^= 0xff
	return map[string][]byte{
		"wrong checksum":  badCRC,
		"missing trailer": bytes.Clone(valid[:len(valid)-8]),
	}
}

func TestExtractRefusesAGzipStreamWithABadTrailer(t *testing.T) {
	for name, data := range gzipTrailerCases(t) {
		t.Run(name, func(t *testing.T) {
			_, _, err := extract(t, data, nil)
			if !errors.Is(err, gzip.ErrChecksum) && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("err = %v, want gzip.ErrChecksum or io.ErrUnexpectedEOF", err)
			}
		})
	}
}

func TestExtractRefusesDevicesAndFifos(t *testing.T) {
	for name, typeflag := range map[string]byte{"fifo": tar.TypeFifo, "char device": tar.TypeChar, "block device": tar.TypeBlock} {
		t.Run(name, func(t *testing.T) {
			data := rawTarGz(t, []rawEntry{{hdr: tar.Header{Name: "dev", Typeflag: typeflag, Mode: 0o644}}, reg("kept.txt", "ok")})
			if _, _, err := extract(t, data, nil); !errors.Is(err, ErrUnsupportedEntry) {
				t.Fatalf("err = %v, want ErrUnsupportedEntry for a %s entry", err, name)
			}
		})
	}
}

// GitHub tarballs open with a PAX global header that carries the commit; it is
// metadata, not an entry of the tree.
func TestExtractAcceptsThePaxGlobalHeaderOfAGitHubTarball(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "0123abc"}}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "repo-0123abc/a.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	_, n, err := extract(t, buf.Bytes(), &ExtractOpts{StripComponents: 1})

	if err != nil || n != 1 {
		t.Fatalf("extract = (%d, %v), want (1, nil)", n, err)
	}
}
