// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package boundobject

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"
)

func keys(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func content() Content {
	return Content{
		Schema: Schema, Installation: "inst-1", Kind: KindBound, Generation: 7, Sequence: 3,
		IssuedAt: time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
		Timeline: 2, LSN: "0/5A000000", Timelines: []uint32{1, 2},
	}
}

func TestSignedVersionVerifiesToItsContent(t *testing.T) {
	pub, priv := keys(t)
	c := content()
	c.IssuedAt = c.IssuedAt.In(time.FixedZone("BRT", -3*3600))
	body, err := Sign(c, priv)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Verify(body, "inst-1", pub)
	if err != nil {
		t.Fatal(err)
	}
	if !got.IssuedAt.Equal(c.IssuedAt) || got.LSN != c.LSN || got.Sequence != 3 || got.Kind != KindBound {
		t.Errorf("verified %+v, want %+v", got, c)
	}
}

func TestVersionsWithAnotherSequenceHaveAnotherBody(t *testing.T) {
	_, priv := keys(t)
	a := content()
	b := content()
	b.Sequence++
	fa, _ := Sign(a, priv)
	fb, _ := Sign(b, priv)
	if bytes.Equal(fa, fb) {
		t.Error("two versions of one position share a body, and so an ETag")
	}
}

func TestVerifyRefusesWhatNoReaderMayTrust(t *testing.T) {
	pub, priv := keys(t)
	other, _ := keys(t)
	good, err := Sign(content(), priv)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		body         []byte
		installation string
		key          ed25519.PublicKey
	}{
		"another key":          {good, "inst-1", other},
		"another installation": {good, "inst-2", pub},
		"a changed position":   {bytes.Replace(good, []byte(`"0/5A000000"`), []byte(`"0/6A000000"`), 1), "inst-1", pub},
		"spaces added":         {bytes.Replace(good, []byte(`,"kind"`), []byte(`, "kind"`), 1), "inst-1", pub},
		"an unknown field":     {bytes.Replace(good, []byte(`{"schema"`), []byte(`{"extra":1,"schema"`), 1), "inst-1", pub},
		"data after it":        {append(append([]byte{}, good...), []byte(`{}`)...), "inst-1", pub},
		"not JSON":             {[]byte("bound"), "inst-1", pub},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Verify(c.body, c.installation, c.key); !errors.Is(err, ErrInvalid) {
				t.Errorf("err = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestSignRefusesContentNoWriterMayPut(t *testing.T) {
	_, priv := keys(t)
	for name, change := range map[string]func(*Content){
		"another schema":           func(c *Content) { c.Schema = 2 },
		"no installation":          func(c *Content) { c.Installation = "" },
		"an unknown kind":          func(c *Content) { c.Kind = "checkpoint" },
		"generation 0":             func(c *Content) { c.Generation = 0 },
		"sequence 0":               func(c *Content) { c.Sequence = 0 },
		"no issue time":            func(c *Content) { c.IssuedAt = time.Time{} },
		"timeline 0":               func(c *Content) { c.Timeline = 0 },
		"lsn 0/0":                  func(c *Content) { c.LSN = "0/0" },
		"lower-case lsn":           func(c *Content) { c.LSN = "0/5a000000" },
		"an lsn without a slash":   func(c *Content) { c.LSN = "5A000000" },
		"no own timeline":          func(c *Content) { c.Timelines = []uint32{1} },
		"no timelines":             func(c *Content) { c.Timelines = nil },
		"a timeline 0 in the list": func(c *Content) { c.Timelines = []uint32{0, 2} },
	} {
		t.Run(name, func(t *testing.T) {
			c := content()
			change(&c)
			if _, err := Sign(c, priv); !errors.Is(err, ErrInvalid) {
				t.Errorf("err = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestLSNTextRoundTrips(t *testing.T) {
	for _, lsn := range []uint64{1, 0x5A000000, 0x1_0000_0000, 0xFFFFFFFF_FFFFFFFF} {
		got, err := ParseLSN(FormatLSN(lsn))
		if err != nil || got != lsn {
			t.Errorf("%X: parsed %X, %v", lsn, got, err)
		}
	}
	if _, err := ParseLSN("1/" + strings.Repeat("F", 9)); !errors.Is(err, ErrInvalid) {
		t.Errorf("a low half past 32 bits: err = %v", err)
	}
}

func TestAFenceOfAnEmptyObjectFencesNoPosition(t *testing.T) {
	pub, priv := keys(t)
	c := content()
	c.Kind, c.Timeline, c.LSN, c.Timelines = KindFence, 0, "0/0", nil
	body, err := Sign(c, priv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(body, "inst-1", pub); err != nil {
		t.Fatal(err)
	}
	c.Kind = KindBound
	if _, err := Sign(c, priv); !errors.Is(err, ErrInvalid) {
		t.Errorf("a bound of no position: err = %v, want ErrInvalid", err)
	}
	c.Kind, c.LSN = KindFence, "0/1"
	if _, err := Sign(c, priv); !errors.Is(err, ErrInvalid) {
		t.Errorf("a fence on timeline 0 with a position: err = %v, want ErrInvalid", err)
	}
}
