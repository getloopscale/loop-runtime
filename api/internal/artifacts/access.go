// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package artifacts

import (
	"fmt"
	"net/mail"
	"sort"
	"strings"
	"time"
)

// Visibility is who may open an artifact besides its author.
type Visibility string

const (
	// VisibilityPrivate: the author alone, not even the author's teammates.
	VisibilityPrivate Visibility = "private"
	// VisibilityInvited: the author and whoever signs in with an invited
	// email, in any tenant. Nothing is sent to the invited address.
	VisibilityInvited Visibility = "invited"
	// VisibilityPublic: anyone with the link, signed in or not.
	VisibilityPublic Visibility = "public"
)

// MaxInvites bounds the emails invited to one artifact.
const MaxInvites = 50

// ParseVisibility accepts the three modes, spelled exactly.
func ParseVisibility(s string) (Visibility, error) {
	switch v := Visibility(s); v {
	case VisibilityPrivate, VisibilityInvited, VisibilityPublic:
		return v, nil
	}
	return "", fmt.Errorf("visibility must be private, invited or public, got %q", s)
}

// Artifact is one shared artifact. Version is the published version the link
// opens; 0 means no version was published yet.
type Artifact struct {
	ID          string
	TenantID    string
	AuthorID    string
	AuthorEmail string
	Title       string
	Visibility  Visibility
	Version     int
	SizeBytes   int64
	FileCount   int
	// Invites are the emails an artifact in VisibilityInvited opens for,
	// lowercased. They are kept when the visibility changes, and grant
	// nothing outside VisibilityInvited.
	Invites   []string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Viewer is who asks to open an artifact. A nil Viewer is an anonymous visitor.
type Viewer struct {
	UserID   string
	TenantID string
	Email    string
}

// IsAuthor reports whether v wrote r.
func (r Artifact) IsAuthor(v *Viewer) bool {
	return v != nil && v.UserID != "" && v.UserID == r.AuthorID && v.TenantID == r.TenantID
}

// CanView reports whether v may open the published version of r.
func CanView(r Artifact, v *Viewer) bool {
	if r.Version < 1 {
		return false
	}
	if r.IsAuthor(v) {
		return true
	}
	switch r.Visibility {
	case VisibilityPublic:
		return true
	case VisibilityInvited:
		if v == nil || v.Email == "" {
			return false
		}
		email := strings.ToLower(strings.TrimSpace(v.Email))
		for _, invited := range r.Invites {
			if invited == email {
				return true
			}
		}
	}
	return false
}

// NormaliseInvites lowercases, trims, deduplicates and sorts emails, refusing
// any that is not a bare address with a dotted domain.
func NormaliseInvites(emails []string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, len(emails))
	for _, raw := range emails {
		email := strings.ToLower(strings.TrimSpace(raw))
		addr, err := mail.ParseAddress(email)
		if err != nil || addr.Address != email || addr.Name != "" {
			return nil, fmt.Errorf("%q is not an email address", raw)
		}
		_, domain, _ := strings.Cut(email, "@")
		if !strings.Contains(domain, ".") {
			return nil, fmt.Errorf("%q is not an email address with a full domain", raw)
		}
		if !seen[email] {
			seen[email] = true
			out = append(out, email)
		}
	}
	if len(out) > MaxInvites {
		return nil, fmt.Errorf("an artifact can be shared with at most %d emails", MaxInvites)
	}
	sort.Strings(out)
	return out, nil
}
