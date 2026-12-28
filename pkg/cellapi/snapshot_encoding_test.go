// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellapi

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/quick"
)

// canonicalLike is JSON shaped as a snapshot: many objects that repeat the same labels, as
// the renderer writes them.
func canonicalLike(objects int) []byte {
	var b strings.Builder
	b.WriteString(`{"schemaVersion":1,"objects":[`)
	for i := range objects {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"root":"app-%03d-workload","manifest":{"apiVersion":"v1","kind":"Service","metadata":{"name":"app-%03d","labels":{"app.kubernetes.io/managed-by":"loop-runtime","runtime.getloopscale.com/tenant":"tenant-a"}}}}`, i, i)
	}
	b.WriteString(`]}`)
	return []byte(b.String())
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// What EncodeSnapshotGzip writes, DecodeSnapshot reads back byte for byte, and the digest is
// the canonical bytes' in both encodings.
func TestASnapshotDecodesToItsCanonicalBytesInEitherEncoding(t *testing.T) {
	check := func(canonical []byte) bool {
		encoded, err := EncodeSnapshotGzip(canonical)
		if err != nil {
			t.Logf("encode: %v", err)
			return false
		}
		for _, c := range []struct {
			encoding string
			raw      []byte
		}{{SnapshotEncodingIdentity, canonical}, {SnapshotEncodingGzip, encoded}} {
			got, err := DecodeSnapshot(c.encoding, c.raw)
			if err != nil || !bytes.Equal(got, canonical) {
				t.Logf("decode %q: %v, equal %t", c.encoding, err, bytes.Equal(got, canonical))
				return false
			}
			d, err := SnapshotDigest(c.encoding, c.raw)
			if err != nil || d != digest(canonical) {
				t.Logf("digest %q: %v, %s want %s", c.encoding, err, d, digest(canonical))
				return false
			}
		}
		return true
	}
	if err := quick.Check(func(b []byte) bool { return len(b) == 0 || check(b) }, &quick.Config{MaxCount: 500}); err != nil {
		t.Fatal(err)
	}
	if !check(canonicalLike(200)) {
		t.Fatal("a snapshot shaped canonical does not round trip")
	}
}

// The gzip of a snapshot-shaped JSON is several times smaller: the room the encoding gives
// is what lets a snapshot grow past MaxSnapshotBytes of canonical bytes.
func TestASnapshotShapedJSONCompressesSeveralTimes(t *testing.T) {
	canonical := canonicalLike(4000)
	encoded, err := EncodeSnapshotGzip(canonical)
	if err != nil {
		t.Fatal(err)
	}
	if ratio := float64(len(canonical)) / float64(len(encoded)); ratio < 5 {
		t.Fatalf("%d canonical bytes encode to %d, a ratio of %.1f, want at least 5", len(canonical), len(encoded), ratio)
	}
}

// One input, one output: the same canonical bytes encode to the same bytes in this process,
// again, and in other processes with other GOMAXPROCS, so every API replica sends the same
// bytes for one snapshot.
func TestTheGzipOfASnapshotIsAFunctionOfItsBytes(t *testing.T) {
	canonical := canonicalLike(3000)
	if os.Getenv("SNAPSHOT_ENCODING_CHILD") == "1" {
		encoded, err := EncodeSnapshotGzip(canonical)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("encoded-digest %s\n", digest(encoded))
		return
	}
	first, err := EncodeSnapshotGzip(canonical)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		again, err := EncodeSnapshotGzip(canonical)
		if err != nil || !bytes.Equal(again, first) {
			t.Fatalf("a second encoding in the same process differs (%v)", err)
		}
	}
	for _, procs := range []string{"1", "2", "8"} {
		cmd := exec.Command(os.Args[0], "-test.run", "^TestTheGzipOfASnapshotIsAFunctionOfItsBytes$", "-test.count=1")
		cmd.Env = append(os.Environ(), "SNAPSHOT_ENCODING_CHILD=1", "GOMAXPROCS="+procs)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("the process with GOMAXPROCS=%s: %v\n%s", procs, err, out)
		}
		if want := "encoded-digest " + digest(first); !strings.Contains(string(out), want) {
			t.Fatalf("the process with GOMAXPROCS=%s encodes to other bytes:\n%s\nwant %s", procs, out, want)
		}
	}
	h, err := gzip.NewReader(bytes.NewReader(first))
	if err != nil {
		t.Fatal(err)
	}
	if h.Name != "" || h.Comment != "" || !h.ModTime.IsZero() || h.Extra != nil {
		t.Fatalf("the gzip header carries name %q comment %q time %s extra %v, want none", h.Name, h.Comment, h.ModTime, h.Extra)
	}
}

// A few hundred bytes of gzip that inflate to far more than the cell may hold are refused,
// once the bound is passed and not after the whole stream.
func TestAZipBombIsRefusedAtTheDecodedBound(t *testing.T) {
	var bomb bytes.Buffer
	w, err := gzip.NewWriterLevel(&bomb, gzip.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	zeros := make([]byte, 1<<20)
	for range 64 {
		if _, err := w.Write(zeros); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if bomb.Len() > MaxSnapshotBytes {
		t.Fatalf("the bomb is %d bytes, above what travels; the test proves nothing", bomb.Len())
	}
	if _, err := DecodeSnapshot(SnapshotEncodingGzip, bomb.Bytes()); !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("decode a gzip of 64 MiB: %v, want ErrSnapshotTooLarge", err)
	}
	if _, err := SnapshotDigest(SnapshotEncodingGzip, bomb.Bytes()); !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("digest a gzip of 64 MiB: %v, want ErrSnapshotTooLarge", err)
	}
	exact := bytes.Repeat([]byte{'a'}, MaxDecodedSnapshotBytes)
	encoded, err := EncodeSnapshotGzip(exact)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeSnapshot(SnapshotEncodingGzip, encoded); err != nil {
		t.Fatalf("decode exactly MaxDecodedSnapshotBytes: %v", err)
	}
	over, err := EncodeSnapshotGzip(append(exact, 'a'))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeSnapshot(SnapshotEncodingGzip, over); !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("decode one byte above MaxDecodedSnapshotBytes: %v, want ErrSnapshotTooLarge", err)
	}
}

// What travels is bounded in either encoding, and what is not one of the two encodings, or
// does not decode, is refused with its own error.
func TestASnapshotThatDoesNotTravelIsRefused(t *testing.T) {
	big := make([]byte, MaxSnapshotBytes+1)
	rand.New(rand.NewSource(1)).Read(big)
	if _, err := DecodeSnapshot(SnapshotEncodingIdentity, big); !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("identity above MaxSnapshotBytes: %v, want ErrSnapshotTooLarge", err)
	}
	if _, err := DecodeSnapshot(SnapshotEncodingIdentity, big[:MaxSnapshotBytes]); err != nil {
		t.Fatalf("identity at MaxSnapshotBytes: %v", err)
	}
	if _, err := DecodeSnapshot(SnapshotEncodingGzip, big); !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("gzip above MaxSnapshotBytes: %v, want ErrSnapshotTooLarge", err)
	}
	for name, c := range map[string]struct {
		encoding string
		raw      []byte
	}{
		"an unknown encoding":       {"br", []byte("{}")},
		"bytes that are not gzip":   {SnapshotEncodingGzip, []byte("{}")},
		"a gzip stream cut short":   {SnapshotEncodingGzip, mustGzip(t, canonicalLike(10))[:40]},
		"a gzip with trailing data": {SnapshotEncodingGzip, append(mustGzip(t, []byte("{}")), 'x')},
		"two gzip members":          {SnapshotEncodingGzip, append(mustGzip(t, []byte("{}")), mustGzip(t, []byte("{}"))...)},
		"an empty gzip snapshot":    {SnapshotEncodingGzip, nil},
	} {
		if _, err := DecodeSnapshot(c.encoding, c.raw); !errors.Is(err, ErrSnapshotEncoding) {
			t.Errorf("%s: %v, want ErrSnapshotEncoding", name, err)
		}
		if _, err := SnapshotDigest(c.encoding, c.raw); !errors.Is(err, ErrSnapshotEncoding) {
			t.Errorf("digest of %s: %v, want ErrSnapshotEncoding", name, err)
		}
	}
}

func mustGzip(t *testing.T, b []byte) []byte {
	t.Helper()
	out, err := EncodeSnapshotGzip(b)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Whatever bytes arrive, the decoder answers, never above its bounds, and what it decodes
// encodes back to bytes that decode to the same thing.
func FuzzDecodeSnapshot(f *testing.F) {
	f.Add([]byte("{}"))
	f.Add(mustGzipF(f, canonicalLike(5)))
	f.Add(mustGzipF(f, []byte{}))
	f.Fuzz(func(t *testing.T, raw []byte) {
		got, err := DecodeSnapshot(SnapshotEncodingGzip, raw)
		d, derr := SnapshotDigest(SnapshotEncodingGzip, raw)
		if (err == nil) != (derr == nil) {
			t.Fatalf("decode %v but digest %v", err, derr)
		}
		if err != nil {
			if !errors.Is(err, ErrSnapshotEncoding) && !errors.Is(err, ErrSnapshotTooLarge) {
				t.Fatalf("an error of neither kind: %v", err)
			}
			return
		}
		if len(got) > MaxDecodedSnapshotBytes {
			t.Fatalf("decoded %d bytes, above %d", len(got), MaxDecodedSnapshotBytes)
		}
		if d != digest(got) {
			t.Fatalf("digest %s, want the decoded bytes' %s", d, digest(got))
		}
		again, err := EncodeSnapshotGzip(got)
		if err != nil {
			t.Fatal(err)
		}
		back, err := DecodeSnapshot(SnapshotEncodingGzip, again)
		if err != nil || !bytes.Equal(back, got) {
			t.Fatalf("the re-encoding does not decode to the same bytes: %v", err)
		}
	})
}

func mustGzipF(f *testing.F, b []byte) []byte {
	out, err := EncodeSnapshotGzip(b)
	if err != nil {
		f.Fatal(err)
	}
	return out
}

// A release holds the bytes as they came, and its reader takes the encoding from them: any
// JSON object reads as the identity, its gzip as gzip, and both decode to it with its digest.
// Bytes that open with the gzip magic and do not decode are refused, never read as the
// identity.
func TestAStoredSnapshotNamesItsEncodingByItsBytes(t *testing.T) {
	check := func(fields map[string]string) bool {
		canonical, err := json.Marshal(fields)
		if err != nil {
			t.Logf("marshal: %v", err)
			return false
		}
		encoded, err := EncodeSnapshotGzip(canonical)
		if err != nil {
			t.Logf("encode: %v", err)
			return false
		}
		for _, c := range []struct {
			raw  []byte
			want string
		}{{canonical, SnapshotEncodingIdentity}, {encoded, SnapshotEncodingGzip}} {
			got, err := DecodeStoredSnapshot(c.raw)
			d, derr := StoredSnapshotDigest(c.raw)
			if StoredSnapshotEncoding(c.raw) != c.want || err != nil || derr != nil || !bytes.Equal(got, canonical) || d != digest(canonical) {
				t.Logf("%q: read as %q, decoded %v %v, digest %s %v", c.raw, StoredSnapshotEncoding(c.raw), err, bytes.Equal(got, canonical), d, derr)
				return false
			}
		}
		return true
	}
	if err := quick.Check(check, &quick.Config{MaxCount: 500}); err != nil {
		t.Fatal(err)
	}
	if !check(map[string]string{"schemaVersion": "1"}) {
		t.Fatal("a snapshot does not round trip as it is stored")
	}
	for _, raw := range [][]byte{{0x1f, 0x8b}, append([]byte{0x1f, 0x8b, 0x08}, canonicalLike(1)...)} {
		if _, err := DecodeStoredSnapshot(raw); !errors.Is(err, ErrSnapshotEncoding) {
			t.Fatalf("% x...: %v, want ErrSnapshotEncoding", raw[:3], err)
		}
		if _, err := StoredSnapshotDigest(raw); !errors.Is(err, ErrSnapshotEncoding) {
			t.Fatalf("digest of % x...: %v, want ErrSnapshotEncoding", raw[:3], err)
		}
	}
}
