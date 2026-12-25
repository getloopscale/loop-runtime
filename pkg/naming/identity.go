// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package naming

import (
	"crypto/sha256"
	"encoding/base32"
	"fmt"
	"strconv"
	"strings"
)

// IdentityHashLength is the number of characters IdentityHash returns: 12 base32
// characters, 60 bits.
const IdentityHashLength = 12

// identityEncoding is lowercase base32 without padding, so a hash is a valid run of
// DNS label characters.
var identityEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// IdentityHash returns a short, stable hash of the exact parts, in order. Every part
// enters the hash with its length in front, so ("a-b", "c") and ("a", "b-c") hash
// differently even though both join to "a-b-c" (getloopscale/loop-runtime#1387).
//
// 60 bits keep a forged match out of reach: finding parts that hash like another
// tenant's name takes about 2^60 tries.
func IdentityHash(parts ...string) string {
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(strconv.Itoa(len(p)))
		b.WriteByte(':')
		b.WriteString(p)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return identityEncoding.EncodeToString(sum[:])[:IdentityHashLength]
}

// IdentityName is prefix, then the readable text cut to what fits, then "-" and the
// IdentityHash of the identity parts. The readable text is only for people: the hash
// alone tells two names apart, so cutting the text never makes two names collide.
// prefix is kept whole; when nothing of the readable text fits, the name is the
// prefix and the hash.
func IdentityName(prefix, readable string, maxLength int, identity ...string) string {
	hash := IdentityHash(identity...)
	room := maxLength - len(prefix) - len(hash) - 1
	if room > 0 {
		if text := truncateLabel(readable, room); text != "" {
			return prefix + text + "-" + hash
		}
	}
	return prefix + hash
}

// composeTenantScopedName checks that every part is set and builds the IdentityName
// of them, validated as an RFC 1123 label. The tenant stays whole at the start,
// after fixedPrefix, so a tenant's resources can still be selected by
// "<fixedPrefix><tenant>-"; it is part of the hash as well.
func composeTenantScopedName(resourceKind, fixedPrefix string, tenant namePart, parts ...namePart) (string, error) {
	if tenant.value == "" {
		return "", fmt.Errorf("%s: %s must not be empty", resourceKind, tenant.label)
	}
	values := make([]string, len(parts))
	for i, p := range parts {
		if p.value == "" {
			return "", fmt.Errorf("%s: %s must not be empty", resourceKind, p.label)
		}
		values[i] = p.value
	}
	name := IdentityName(fixedPrefix+tenant.value+"-", strings.Join(values, "-"), MaxKubernetesNameLength, append([]string{tenant.value}, values...)...)
	return validateComposed(resourceKind, name)
}

func validateComposed(resourceKind, name string) (string, error) {
	if err := ValidateKubernetesName(name); err != nil {
		return "", fmt.Errorf("%s %q: %w", resourceKind, name, err)
	}
	return name, nil
}
