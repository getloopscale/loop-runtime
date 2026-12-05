// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package artifacts

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ContentRef names one version of one artifact, which is what a content token
// grants access to.
type ContentRef struct {
	TenantID   string `json:"t"`
	ArtifactID string `json:"r"`
	Version    int    `json:"v"`
}

// ErrInvalidContentToken is returned for a token that is malformed, signed
// with another key or expired. The content host answers 404 to all three.
var ErrInvalidContentToken = errors.New("invalid or expired artifact content token")

// contentKeyLabel separates the content key from every other use of the
// secret it is derived from.
const contentKeyLabel = "loop-runtime artifacts content token v1"

// DeriveContentKey derives the key that signs content tokens from a secret the
// API already holds. Rotating that secret invalidates the tokens in flight,
// which live for minutes; the console asks for a new one on the next view.
func DeriveContentKey(secret string) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(contentKeyLabel))
	return mac.Sum(nil)
}

type tokenPayload struct {
	ContentRef
	Expires int64 `json:"e"`
}

var tokenEncoding = base64.RawURLEncoding

// SignContentToken grants read access to ref until expires. The token goes in
// a URL path segment: it uses the URL-safe alphabet with no padding.
func SignContentToken(key []byte, ref ContentRef, expires time.Time) string {
	payload, _ := json.Marshal(tokenPayload{ContentRef: ref, Expires: expires.Unix()})
	encoded := tokenEncoding.EncodeToString(payload)
	return encoded + "." + tokenEncoding.EncodeToString(sign(key, encoded))
}

// VerifyContentToken returns the version a token grants, refusing a token
// that is malformed, carries a signature of another key or expired at now.
func VerifyContentToken(key []byte, token string, now time.Time) (ContentRef, error) {
	encoded, sig, ok := strings.Cut(token, ".")
	if !ok || encoded == "" || sig == "" {
		return ContentRef{}, ErrInvalidContentToken
	}
	gotSig, err := tokenEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(gotSig, sign(key, encoded)) {
		return ContentRef{}, ErrInvalidContentToken
	}
	raw, err := tokenEncoding.DecodeString(encoded)
	if err != nil {
		return ContentRef{}, ErrInvalidContentToken
	}
	var p tokenPayload
	if err := json.Unmarshal(raw, &p); err != nil || p.TenantID == "" || p.ArtifactID == "" || p.Version < 1 {
		return ContentRef{}, ErrInvalidContentToken
	}
	if !now.Before(time.Unix(p.Expires, 0)) {
		return ContentRef{}, ErrInvalidContentToken
	}
	return p.ContentRef, nil
}

func sign(key []byte, encoded string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(encoded))
	return mac.Sum(nil)
}

// ArtifactPrefix is where every version of an artifact is stored.
func ArtifactPrefix(tenantID, artifactID string) string {
	return fmt.Sprintf("artifacts/%s/%s/", tenantID, artifactID)
}

// ObjectKey is where one file of one version is stored. filePath must have
// passed CleanFilePath.
func ObjectKey(ref ContentRef, filePath string) string {
	return fmt.Sprintf("%sv%d/%s", ArtifactPrefix(ref.TenantID, ref.ArtifactID), ref.Version, filePath)
}
