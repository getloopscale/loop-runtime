// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"sort"
	"strings"
)

// CoreSecretCopies maps the name of each Secret an API before #1402 wrote for the tenant in
// loop-runtime-system on core (secret-<tenant>-<app>-<name>) to its resourceVersion. kubectl
// receives the objects; only names and versions are printed.
func CoreSecretCopies(ctx context.Context, kubectl Kubectl, tenantID string) (map[string]string, error) {
	out, err := kubectl(ctx, "--context", "core", "-n", "loop-runtime-system", "get", "secrets",
		"-o", `jsonpath={range .items[*]}{.metadata.name}{" "}{.metadata.resourceVersion}{"\n"}{end}`)
	if err != nil {
		return nil, err
	}
	return parseSecretCopies(out, tenantID), nil
}

func parseSecretCopies(out, tenantID string) map[string]string {
	prefix := "secret-" + strings.ToLower(tenantID) + "-"
	copies := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		name, version, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok && strings.HasPrefix(name, prefix) {
			copies[name] = version
		}
	}
	return copies
}

// SecretCopiesWrittenSince lists, sorted, the copies that are new in after or whose
// resourceVersion changed: the ones written between the two reads.
func SecretCopiesWrittenSince(before, after map[string]string) []string {
	var written []string
	for name, version := range after {
		if before[name] != version {
			written = append(written, name)
		}
	}
	sort.Strings(written)
	return written
}
