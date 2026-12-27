// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellapi

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// A snapshot travels to the cell in one of two encodings. The canonical bytes are the
// renderer's JSON: the API's outbox stores them, and every digest of a snapshot, on the API
// and in the cell, is the hex SHA-256 of them. The gzip encoding only carries them.
const (
	// SnapshotEncodingIdentity is the canonical bytes as they are.
	SnapshotEncodingIdentity = ""
	// SnapshotEncodingGzip is the canonical bytes compressed by EncodeSnapshotGzip.
	SnapshotEncodingGzip = "gzip"
)

// SnapshotEncodingsHeader is the header of a claim in which the cell names the encodings it
// reads besides the identity, comma separated. A header, not a field of the claim's body: a
// gateway of an earlier release refuses a body with a field it does not know, and ignores a
// header.
const SnapshotEncodingsHeader = "X-LoopScale-Snapshot-Encodings"

// MaxSnapshotBytes bounds the bytes of a snapshot as it travels, in its encoding: the release
// carries them in base64 within the 768 KiB of the spec the dispatcher sends
// (operators/api/v1, the status bounds). A cell that reads only the identity takes canonical
// bytes up to this bound.
const MaxSnapshotBytes = 512 << 10

// MaxDecodedSnapshotBytes bounds the canonical bytes of a snapshot, so a small encoded
// snapshot cannot make the cell hold more than its memory budget (a zip bomb).
//
// It is SnapshotMemoryBudget over 32. The release controller runs one pass at a time
// (controller-runtime's default of one concurrent reconcile, which releaseapply keeps), and a
// pass holds one snapshot: its canonical bytes and what parsing them allocates, about 20 bytes
// per canonical byte on the shared fixtures (Observed on 2026-12-27,
// celldelivery.TestAParsedSnapshotStaysWithinTheOperatorsMemoryBudget, which holds the bound
// against a fresh measure). 32 leaves room for the copies a pass makes after parsing. At 4 MiB
// the bound is about eight times the canonical bytes of the largest render of a revision,
// 64 servers (manifests.TestTheLargestRenderLeavesRoomAsItTravels).
const MaxDecodedSnapshotBytes = SnapshotMemoryBudget / 32

// SnapshotMemoryBudget is the memory one pass of the cell operator may take to hold a
// snapshot, its canonical bytes and its parsed objects. It is a requirement on the operator's
// deployment, not a measure of it: the memory limit of the cell operator's container must
// leave this much beside its caches and the agent's batch, which the agent hashes as a
// stream and never decodes whole.
const SnapshotMemoryBudget = 128 << 20

// ErrSnapshotEncoding is an encoding the reader does not know, or encoded bytes that do not
// decode.
var ErrSnapshotEncoding = errors.New("cell API: the snapshot does not decode")

// ErrSnapshotTooLarge is a snapshot above MaxSnapshotBytes as it travels, or above
// MaxDecodedSnapshotBytes once decoded.
var ErrSnapshotTooLarge = errors.New("cell API: the snapshot is too large")

// EncodeSnapshotGzip compresses canonical bytes. The output is a function of the input
// alone: no name or time in the header, one compression level, one writer, so every API
// replica sends the same bytes for one snapshot.
func EncodeSnapshotGzip(canonical []byte) ([]byte, error) {
	var out bytes.Buffer
	w, err := gzip.NewWriterLevel(&out, gzip.BestCompression)
	if err != nil {
		return nil, fmt.Errorf("cell API: encode the snapshot: %w", err)
	}
	if _, err := w.Write(canonical); err != nil {
		return nil, fmt.Errorf("cell API: encode the snapshot: %w", err)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("cell API: encode the snapshot: %w", err)
	}
	return out.Bytes(), nil
}

// SnapshotDigest is the hex SHA-256 of the canonical bytes of a snapshot in encoding, with
// DecodeSnapshot's refusals. It hashes the decoded bytes as they come and never holds them
// whole.
func SnapshotDigest(encoding string, raw []byte) (string, error) {
	sum := sha256.New()
	if err := decodeInto(sum, encoding, raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// DecodeSnapshot returns the canonical bytes of a snapshot in encoding. It refuses an
// unknown encoding and bytes that do not decode with ErrSnapshotEncoding, and encoded bytes
// above MaxSnapshotBytes or canonical bytes above MaxDecodedSnapshotBytes with
// ErrSnapshotTooLarge, reading no more than one byte past that bound.
func DecodeSnapshot(encoding string, raw []byte) ([]byte, error) {
	var out bytes.Buffer
	if err := decodeInto(&out, encoding, raw); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// StoredSnapshotEncoding is the encoding of a snapshot a release holds, read from its bytes:
// gzip when they open with the gzip magic (RFC 1952, 1f 8b), the identity otherwise. The
// canonical bytes are a JSON object and open with '{', so the two never meet. The release
// names no encoding in a field of its own: a field is kept by whichever writer set it, and
// an apply that omits it, from this agent or from one of an earlier release, would leave a
// stale encoding over new bytes. The bytes cannot disagree with themselves.
func StoredSnapshotEncoding(raw []byte) string {
	if bytes.HasPrefix(raw, gzipMagic) {
		return SnapshotEncodingGzip
	}
	return SnapshotEncodingIdentity
}

var gzipMagic = []byte{0x1f, 0x8b}

// DecodeStoredSnapshot is DecodeSnapshot in the encoding the bytes name.
func DecodeStoredSnapshot(raw []byte) ([]byte, error) {
	return DecodeSnapshot(StoredSnapshotEncoding(raw), raw)
}

// StoredSnapshotDigest is SnapshotDigest in the encoding the bytes name.
func StoredSnapshotDigest(raw []byte) (string, error) {
	return SnapshotDigest(StoredSnapshotEncoding(raw), raw)
}

// decodeInto writes the canonical bytes of raw to w, within the bounds.
func decodeInto(w io.Writer, encoding string, raw []byte) error {
	if len(raw) > MaxSnapshotBytes {
		return fmt.Errorf("%w: %d bytes in encoding %q, at most %d", ErrSnapshotTooLarge, len(raw), encoding, MaxSnapshotBytes)
	}
	switch encoding {
	case SnapshotEncodingIdentity:
		_, err := w.Write(raw)
		return err
	case SnapshotEncodingGzip:
	default:
		return fmt.Errorf("%w: encoding %q is not one of %q and %q", ErrSnapshotEncoding, encoding, SnapshotEncodingIdentity, SnapshotEncodingGzip)
	}
	src := bufio.NewReader(bytes.NewReader(raw))
	r, err := gzip.NewReader(src)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSnapshotEncoding, err)
	}
	// One member: EncodeSnapshotGzip writes one, and a second would be bytes no digest
	// of the API covers.
	r.Multistream(false)
	n, err := io.Copy(w, io.LimitReader(r, MaxDecodedSnapshotBytes+1))
	switch {
	case err != nil:
		return fmt.Errorf("%w: %w", ErrSnapshotEncoding, err)
	case n > MaxDecodedSnapshotBytes:
		return fmt.Errorf("%w: it decodes to more than %d bytes", ErrSnapshotTooLarge, MaxDecodedSnapshotBytes)
	}
	if err := r.Close(); err != nil {
		return fmt.Errorf("%w: %w", ErrSnapshotEncoding, err)
	}
	if _, err := src.ReadByte(); err != io.EOF {
		return fmt.Errorf("%w: bytes after the gzip stream", ErrSnapshotEncoding)
	}
	return nil
}
