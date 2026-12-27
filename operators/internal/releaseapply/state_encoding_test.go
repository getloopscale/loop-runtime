// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"bytes"
	"compress/gzip"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// gzipped is r with its snapshot in gzip, the same canonical bytes.
func gzipped(t *testing.T, r *loopruntimev1.EnvironmentRelease) *loopruntimev1.EnvironmentRelease {
	t.Helper()
	encoded, err := cellapi.EncodeSnapshotGzip(r.Spec.Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	r = r.DeepCopy()
	r.Spec.Snapshot = encoded
	return r
}

// The intent names the canonical bytes' digest, whatever the encoding: a release in gzip
// records the digest of what it decodes to, and an intent recorded over one encoding holds
// the same content in the other, in both orders. An operator upgraded past an intent it
// recorded over the identity goes on with it.
func TestTheIntentHoldsTheCanonicalDigestInEitherEncoding(t *testing.T) {
	plain := release(1, 3, 1, "snapshot-3")
	want := loopruntimev1.ReleaseIntent{Epoch: 1, Revision: 3, Generation: 1, SnapshotDigest: SnapshotDigest([]byte("snapshot-3"))}
	if d := Admit(gzipped(t, plain)); d.Status.Intent == nil || *d.Status.Intent != want {
		t.Fatalf("intent of a release in gzip %+v, want %+v", d.Status.Intent, want)
	}
	for name, c := range map[string]struct {
		recorded, read *loopruntimev1.EnvironmentRelease
	}{
		"recorded over the identity, read in gzip": {plain, gzipped(t, plain)},
		"recorded over gzip, read in the identity": {gzipped(t, plain), plain},
	} {
		r := c.read.DeepCopy()
		r.Status = accepted(t, c.recorded).Status
		if d := Admit(r); d.Persist || !d.Effects {
			t.Fatalf("%s: persist %t, effects %t; want the revision to go on with its intent", name, d.Persist, d.Effects)
		}
		r.Status.Components = []loopruntimev1.ComponentStatus{{Name: "web", Role: "server-direct", Epoch: 1, Revision: 3, Generation: 1, State: loopruntimev1.ComponentReady, Reason: "Ready"}}
		Certify(r, &r.Status, []string{"web"}, "")
		if c := condition(r.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionTrue {
			t.Fatalf("%s: Ready %+v, want True", name, c)
		}
	}
}

// A release whose snapshot does not decode records no intent and starts no effect: bytes
// that open as gzip and are not, a gzip stream with bytes after it or a second member, bytes
// past what travels, and a gzip that inflates past what the cell may hold.
func TestAReleaseWhoseSnapshotDoesNotDecodeIsRefused(t *testing.T) {
	gz := func(b []byte) []byte {
		out, err := cellapi.EncodeSnapshotGzip(b)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	var bomb bytes.Buffer
	w, err := gzip.NewWriterLevel(&bomb, gzip.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	zeros := make([]byte, 1<<20)
	for range cellapi.MaxDecodedSnapshotBytes>>20 + 1 {
		if _, err := w.Write(zeros); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string][]byte{
		"bytes that open as gzip and are not": []byte("\x1f\x8bnot gzip"),
		"a gzip with bytes after it":          append(gz([]byte("snapshot-3")), 'x'),
		"a gzip of two members":               append(gz([]byte("snapshot-3")), gz([]byte("more"))...),
		"identity bytes past what travels":    bytes.Repeat([]byte("a"), cellapi.MaxSnapshotBytes+1),
		"a gzip that inflates past the bound": bomb.Bytes(),
	} {
		r := release(1, 3, 1, "")
		r.Spec.Snapshot = raw
		d := Admit(r)
		// Every case reports, so a broken guard names each input it lets through.
		if d.Effects || d.Status.Intent != nil {
			t.Errorf("%s: effects %t, intent %+v; want neither", name, d.Effects, d.Status.Intent)
			continue
		}
		if c := condition(d.Status, loopruntimev1.TypeStalled); c == nil || c.Status != metav1.ConditionTrue || c.Reason != ReasonSnapshotInvalid {
			t.Errorf("%s: Stalled %+v, want True/%s", name, c, ReasonSnapshotInvalid)
		}
	}
	held := accepted(t, release(1, 3, 1, "snapshot-3"))
	broken := held.DeepCopy()
	broken.Spec.Snapshot = []byte("\x1f\x8bnot gzip")
	if d := Admit(broken); d.Effects {
		t.Fatal("a release whose recorded intent's snapshot no longer decodes started effects")
	}
}
