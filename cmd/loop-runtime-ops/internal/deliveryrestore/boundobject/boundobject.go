// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package boundobject is the content of one version of the bound object of #1309: the
// position the primary may confirm up to, or the fence a restore puts before it lists. The
// API's bound writer and the restore write it, and cells read the fence's generation.
//
// A version is canonical JSON (encoding/json of Content: fields in declaration order, no
// whitespace) with an Ed25519 signature over the content without the signature. The public
// key is pinned in the install manifest. sequence grows by one per version and issued_at is
// the writer's clock, so no two versions have the same body, and a PUT conditioned on one
// version's ETag never matches another's.
package boundobject

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// Schema is the version of the content this package writes and reads.
const Schema = 1

// Kind says what a version is.
type Kind string

const (
	// KindBound is a position the primary may confirm up to.
	KindBound Kind = "bound"
	// KindFence is a restore's fence. Its position and timelines copy the bound it fenced,
	// or are timeline 0, 0/0 and none when the object held no bound.
	KindFence Kind = "fence"
)

// Content is one version, without its signature. The field order is the canonical order.
type Content struct {
	Schema       int       `json:"schema"`
	Installation string    `json:"installation"`
	Kind         Kind      `json:"kind"`
	Generation   int64     `json:"generation"`
	Sequence     int64     `json:"sequence"`
	IssuedAt     time.Time `json:"issued_at"`
	Timeline     uint32    `json:"timeline"`
	// LSN is PostgreSQL's text form, X/Y in hexadecimal.
	LSN string `json:"lsn"`
	// Timelines are every timeline a bound was written on, Timeline included.
	Timelines []uint32 `json:"timelines"`
}

type signed struct {
	Content
	Signature string `json:"signature"`
}

// ErrInvalid is a version no reader may trust: a bad signature, another installation, an
// unknown schema or kind, or a field out of its range.
var ErrInvalid = errors.New("the bound object's version is not valid")

var lsnText = regexp.MustCompile(`^[0-9A-F]{1,8}/[0-9A-F]{1,8}$`)

// ParseLSN reads PostgreSQL's text form of a WAL position.
func ParseLSN(text string) (uint64, error) {
	if !lsnText.MatchString(text) {
		return 0, fmt.Errorf("%w: lsn %q is not X/Y in upper-case hexadecimal", ErrInvalid, text)
	}
	var hi, lo uint64
	for i := range text {
		if text[i] == '/' {
			var err error
			if hi, err = strconv.ParseUint(text[:i], 16, 32); err != nil {
				return 0, fmt.Errorf("%w: lsn %q: %w", ErrInvalid, text, err)
			}
			if lo, err = strconv.ParseUint(text[i+1:], 16, 32); err != nil {
				return 0, fmt.Errorf("%w: lsn %q: %w", ErrInvalid, text, err)
			}
			break
		}
	}
	return hi<<32 | lo, nil
}

// FormatLSN is PostgreSQL's text form of a WAL position.
func FormatLSN(lsn uint64) string { return fmt.Sprintf("%X/%X", lsn>>32, lsn&0xFFFFFFFF) }

// check refuses content no writer may put.
func (c Content) check() error {
	switch {
	case c.Schema != Schema:
		return fmt.Errorf("%w: schema %d, this reader knows %d", ErrInvalid, c.Schema, Schema)
	case c.Installation == "":
		return fmt.Errorf("%w: no installation", ErrInvalid)
	case c.Kind != KindBound && c.Kind != KindFence:
		return fmt.Errorf("%w: kind %q", ErrInvalid, c.Kind)
	case c.Generation < 1:
		return fmt.Errorf("%w: generation %d", ErrInvalid, c.Generation)
	case c.Sequence < 1:
		return fmt.Errorf("%w: sequence %d", ErrInvalid, c.Sequence)
	case c.IssuedAt.IsZero():
		return fmt.Errorf("%w: no issue time", ErrInvalid)
	}
	// A fence put on an object that held no bound yet fences no position.
	if c.Kind == KindFence && c.Timeline == 0 && c.LSN == "0/0" && len(c.Timelines) == 0 {
		return nil
	}
	if c.Timeline < 1 {
		return fmt.Errorf("%w: timeline %d", ErrInvalid, c.Timeline)
	}
	lsn, err := ParseLSN(c.LSN)
	if err != nil {
		return err
	}
	if lsn == 0 {
		return fmt.Errorf("%w: lsn 0/0 is PostgreSQL's invalid position", ErrInvalid)
	}
	own := false
	for _, tl := range c.Timelines {
		if tl < 1 {
			return fmt.Errorf("%w: timelines hold %d", ErrInvalid, tl)
		}
		own = own || tl == c.Timeline
	}
	if !own {
		return fmt.Errorf("%w: timelines %v do not hold the version's own timeline %d", ErrInvalid, c.Timelines, c.Timeline)
	}
	return nil
}

func canonical(c Content) ([]byte, error) {
	c.IssuedAt = c.IssuedAt.UTC()
	return json.Marshal(c)
}

// Sign returns the body of a version: the content and its signature.
func Sign(c Content, key ed25519.PrivateKey) ([]byte, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	msg, err := canonical(c)
	if err != nil {
		return nil, err
	}
	c.IssuedAt = c.IssuedAt.UTC()
	return json.Marshal(signed{Content: c, Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, msg))})
}

// Verify reads a version's body. It refuses a body that is not exactly what Sign writes for
// its content, a bad signature, and a version of another installation.
func Verify(body []byte, installation string, key ed25519.PublicKey) (Content, error) {
	var s signed
	if err := json.Unmarshal(body, &s); err != nil {
		return Content{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := s.Content.check(); err != nil {
		return Content{}, err
	}
	if s.Installation != installation {
		return Content{}, fmt.Errorf("%w: installation %q, want %q", ErrInvalid, s.Installation, installation)
	}
	sig, err := base64.StdEncoding.DecodeString(s.Signature)
	if err != nil {
		return Content{}, fmt.Errorf("%w: signature: %w", ErrInvalid, err)
	}
	msg, err := canonical(s.Content)
	if err != nil {
		return Content{}, err
	}
	if !ed25519.Verify(key, msg, sig) {
		return Content{}, fmt.Errorf("%w: the signature does not match the pinned key", ErrInvalid)
	}
	// A body that verifies but is not in the canonical form (another field order, spacing, a
	// field this reader does not know, or a time zone) would have two encodings, and so two
	// ETags, for one content.
	want, err := json.Marshal(signed{Content: s.Content, Signature: s.Signature})
	if err != nil {
		return Content{}, err
	}
	if !bytes.Equal(body, want) {
		return Content{}, fmt.Errorf("%w: the body is not in the canonical form", ErrInvalid)
	}
	return s.Content, nil
}
