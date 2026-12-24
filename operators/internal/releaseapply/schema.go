// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// statusSchemaFieldsJSON records, for each status schema version, the JSON path of every
// status field it knows, a list element written as []. A version never drops a field of
// an earlier one. TestStatusSchemaVersionCoversEveryStatusField holds it to the type.
//
//go:embed status_schema_fields.json
var statusSchemaFieldsJSON []byte

// fieldSince is the first status schema version that knows each field, and each object or
// list that holds fields: a container is as old as the oldest field under it.
var fieldSince = mustFieldSince(statusSchemaFieldsJSON)

func mustFieldSince(raw []byte) map[string]int64 {
	since, err := parseFieldSince(raw)
	if err != nil {
		panic(fmt.Sprintf("releaseapply: status_schema_fields.json: %v", err))
	}
	return since
}

func parseFieldSince(raw []byte) (map[string]int64, error) {
	byVersion := map[string][]string{}
	if err := json.Unmarshal(raw, &byVersion); err != nil {
		return nil, err
	}
	since := map[string]int64{}
	for _, key := range slices.Sorted(maps.Keys(byVersion)) {
		v, err := strconv.ParseInt(key, 10, 64)
		if err != nil || v < 1 || strconv.FormatInt(v, 10) != key {
			return nil, fmt.Errorf("schema version %q is not a positive integer in decimal with no leading zero", key)
		}
		for _, path := range byVersion[key] {
			for _, p := range withContainers(path) {
				if s, ok := since[p]; !ok || v < s {
					since[p] = v
				}
			}
		}
	}
	return since, nil
}

// withContainers is path and every object or list above it: components[].diagnosis.pod
// gives components, components[], components[].diagnosis and itself.
func withContainers(path string) []string {
	var paths []string
	for i := 0; i < len(path); i++ {
		switch {
		case path[i] == '.':
			paths = append(paths, path[:i])
		case strings.HasPrefix(path[i:], "[]"):
			paths = append(paths, path[:i], path[:i+2])
			i++
		}
	}
	return append(paths, path)
}

// errUnknownStatusField is a status field the schema table does not record: a build that
// writes it was not given its schema version, and writes nothing.
var errUnknownStatusField = errors.New("status field is not recorded in status_schema_fields.json")

// requiredSchema is the lowest status schema version that knows every field present in
// status, an unstructured status, empty objects and lists included: the version an
// operator needs to write it back without loss. A status that holds only fields of version 1 requires 1, whatever version the
// writer knows, so the operator one release back keeps writing it.
func requiredSchema(since map[string]int64, status map[string]any) (int64, error) {
	required := int64(1)
	var walk func(path string, v any) error
	walk = func(path string, v any) error {
		if path != "" {
			s, ok := since[path]
			if !ok {
				return fmt.Errorf("%s: %w", path, errUnknownStatusField)
			}
			required = max(required, s)
		}
		switch v := v.(type) {
		case map[string]any:
			for k, child := range v {
				p := k
				if path != "" {
					p = path + "." + k
				}
				if err := walk(p, child); err != nil {
					return err
				}
			}
			return nil
		case []any:
			for _, child := range v {
				if err := walk(path+"[]", child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk("", status); err != nil {
		return 0, err
	}
	return required, nil
}

// statusPaths is the path of every field, object and list present in status, an
// unstructured status, a list element written as [].
func statusPaths(status map[string]any) map[string]bool {
	paths := map[string]bool{}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		if path != "" {
			paths[path] = true
		}
		switch v := v.(type) {
		case map[string]any:
			for k, child := range v {
				p := k
				if path != "" {
					p = path + "." + k
				}
				walk(p, child)
			}
		case []any:
			for _, child := range v {
				walk(path+"[]", child)
			}
		}
	}
	walk("", status)
	return paths
}

// unwrittenField is a field of status newer than writable that read, the status as the
// operator read it, does not hold: a field this build would be the first to write. The
// fields a newer operator wrote are in read, and the operator one release back writes
// them back. It returns "" when there is none.
func unwrittenField(since map[string]int64, status, read map[string]any, writable int64) (string, int64) {
	held := statusPaths(read)
	for _, p := range slices.Sorted(maps.Keys(statusPaths(status))) {
		if since[p] > writable && !held[p] {
			return p, since[p]
		}
	}
	return "", 0
}

// knownSchema is the status schema version this build knows: the newest the table records.
func knownSchema(since map[string]int64) int64 {
	known := int64(0)
	for _, v := range since {
		known = max(known, v)
	}
	return known
}

// checkStatusSchema refuses a release whose status this operator cannot write back without
// loss.
func checkStatusSchema(release *loopruntimev1.EnvironmentRelease) error {
	if v := release.Status.SchemaVersion; v > loopruntimev1.EnvironmentReleaseStatusSchemaVersion {
		return fmt.Errorf("release %s/%s has status schema %d and this operator knows schema %d: %w",
			release.Namespace, release.Name, v, loopruntimev1.EnvironmentReleaseStatusSchemaVersion, ErrNewerStatusSchema)
	}
	return nil
}
