// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package thirdpartycode checks the code copied into the repository from other projects.
// go-licenses checks the modules a binary imports, and skips the packages of this module, so
// it cannot see a file copied in. This check covers those files:
//
//   - Every directory with a METADATA file, and every child of a third_party directory, is a
//     third-party root. Its METADATA names the project, URL, version, commit, license and
//     license file; the license is one AllowedLicenses lists, and the license file is in the
//     root.
//   - Every Go file in a root carries an SPDX-License-Identifier line naming that license.
//   - THIRD_PARTY_NOTICES at the repository root names every root by its path.
//   - Outside the roots, no file carries another project's license text or an SPDX identifier
//     other than the repository's own.
//
// Apache-2.0 section 4 asks a redistributor for the license text, a notice in each modified
// file, the copyright and attribution notices kept, and the NOTICE file passed on; MIT and the
// BSD licenses ask for the copyright and license text in every copy.
package thirdpartycode

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

// AllowedLicenses are the licenses code may be copied under: permissive, with no source offer
// and no copyleft over the code that uses it.
var AllowedLicenses = []string{"Apache-2.0", "MIT", "BSD-2-Clause", "BSD-3-Clause"}

// OwnLicense is the SPDX identifier of the repository's own code.
const OwnLicense = "LicenseRef-LoopScale-Proprietary"

// NoticesFile is the file, at the repository root, that names every third-party root.
const NoticesFile = "THIRD_PARTY_NOTICES"

// The markers are split so that this file does not match itself.
var (
	spdxMarker     = "SPDX-License-" + "Identifier:"
	foreignMarkers = []string{
		"Licensed under the Apache " + "License",
		"Permission is hereby granted, " + "free of charge",
		"Redistribution and use in source and binary " + "forms",
	}
	// spdxLine captures the whole expression after the marker, up to the end of the line or
	// the end of a block comment: "Apache-2.0 AND GPL-3.0-only" is one expression, not Apache.
	spdxLine = regexp.MustCompile(regexp.QuoteMeta(spdxMarker) + `[ \t]*([^\r\n]*?)[ \t]*(?:\*/.*)?$`)
	// licenseHeader is a comment that names a file's license by its SPDX identifier, as the
	// vendored CRDs do: "# License: Apache-2.0. Unmodified below this header".
	licenseHeader = regexp.MustCompile(`(?m)^[ \t]*(?:#|//|--|\*)[ \t]*License:[ \t]*(Apache-2\.0|MIT|BSD-[23]-Clause|[A-Z][A-Za-z0-9.+-]*-[0-9][A-Za-z0-9.+-]*)\b`)
	commitID      = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// licenseDocument is the name of a license or notice file: LICENSE, LICENSE.txt,
	// LICENSE-MIT, LICENSE.libyaml, COPYING, NOTICE.md and the like, never a source file such
	// as license.go.
	licenseDocument = regexp.MustCompile(`(?i)^(LICEN[CS]E|COPYING|NOTICE)([.-][A-Za-z0-9]+)?$`)
	sourceExtension = regexp.MustCompile(`(?i)\.(go|js|ts|tsx|jsx|py|sh|rs|java|c|h|cc|yaml|yml|json|sql|tf|hcl|toml)$`)
)

// licenseText is a phrase the full text of each allowed license contains, so a placeholder
// or another license under the name LICENSE is refused.
var licenseText = map[string]string{
	"Apache-2.0":   "Apache License",
	"MIT":          "Permission is hereby granted, " + "free of charge",
	"BSD-2-Clause": "Redistribution and use in source and binary " + "forms",
	"BSD-3-Clause": "Redistribution and use in source and binary " + "forms",
}

// metadataKeys are the keys a METADATA file must give.
var metadataKeys = []string{"name", "url", "version", "commit", "license", "license_file", "copyright", "copied"}

// skippedDirs are never walked: version control, installed dependencies, local tool caches.
var skippedDirs = []string{".git", "node_modules", ".envtest", ".terraform", ".task"}

// Config drives the check.
type Config struct {
	Root string
}

// Outcome is the result: Pass with no violations.
type Outcome struct {
	Pass       bool
	Roots      []string
	Violations []string
}

// Verdict is Pass when the check passed and Fail otherwise.
func (o Outcome) Verdict() verdict.Verdict { return verdict.FromPass(o.Pass) }

// Check walks the repository at cfg.Root.
func Check(cfg Config) *Outcome {
	root := cfg.Root
	if root == "" {
		root = "."
	}
	out := &Outcome{}
	roots, err := findRoots(root)
	if err != nil {
		out.Violations = append(out.Violations, fmt.Sprintf("find the third-party roots: %v", err))
		return out
	}
	out.Roots = roots
	notices, err := os.ReadFile(filepath.Join(root, NoticesFile))
	if err != nil && !(errors.Is(err, fs.ErrNotExist) && len(roots) == 0) {
		out.Violations = append(out.Violations, fmt.Sprintf("read %s: %v", NoticesFile, err))
	}
	for _, r := range roots {
		out.Violations = append(out.Violations, checkRoot(root, r, notices)...)
	}
	stray, err := strayLicenses(root, roots)
	if err != nil {
		out.Violations = append(out.Violations, fmt.Sprintf("scan for copied code outside the roots: %v", err))
	}
	out.Violations = append(out.Violations, stray...)
	out.Pass = len(out.Violations) == 0
	return out
}

// findRoots returns, relative to root and with forward slashes, every directory that holds a
// METADATA file and every child directory of a third_party directory.
func findRoots(root string) ([]string, error) {
	set := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if slices.Contains(skippedDirs, d.Name()) {
				return filepath.SkipDir
			}
			if filepath.Base(filepath.Dir(path)) == "third_party" && rel != "." {
				set[rel] = true
			}
			return nil
		}
		if d.Name() == "METADATA" {
			set[filepath.ToSlash(filepath.Dir(rel))] = true
		}
		return nil
	})
	roots := make([]string, 0, len(set))
	for r := range set {
		roots = append(roots, r)
	}
	sort.Strings(roots)
	return roots, err
}

// checkRoot returns the violations of one third-party root.
func checkRoot(repo, rel string, notices []byte) []string {
	var v []string
	dir := filepath.Join(repo, filepath.FromSlash(rel))
	meta, err := readMetadata(filepath.Join(dir, "METADATA"))
	if err != nil {
		return []string{fmt.Sprintf("%s: %v", rel, err)}
	}
	for _, k := range metadataKeys {
		val, ok := meta[k]
		// copied lists the files on the indented lines below it.
		if !ok || (val == "" && k != "copied") {
			v = append(v, fmt.Sprintf("%s/METADATA: no %q", rel, k))
		}
	}
	license := meta["license"]
	if license != "" && !slices.Contains(AllowedLicenses, license) {
		v = append(v, fmt.Sprintf("%s/METADATA: license %q is not one of %s", rel, license, strings.Join(AllowedLicenses, ", ")))
	}
	if c := meta["commit"]; c != "" && !commitID.MatchString(c) {
		v = append(v, fmt.Sprintf("%s/METADATA: commit %q is not a full 40-character commit id", rel, c))
	}
	if lf := meta["license_file"]; lf != "" {
		v = append(v, checkLicenseFile(dir, rel, lf, license)...)
	}
	if !namesRoot(notices, rel) {
		v = append(v, fmt.Sprintf("%s: %s does not name this root", rel, NoticesFile))
	}
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		ids, err := spdxOf(path)
		if err != nil {
			return err
		}
		frel, _ := filepath.Rel(repo, path)
		if len(ids) == 0 {
			v = append(v, fmt.Sprintf("%s: no %s line", filepath.ToSlash(frel), spdxMarker))
		}
		for _, got := range ids {
			if license != "" && got != license {
				v = append(v, fmt.Sprintf("%s: %s %s, and the root's METADATA says %s", filepath.ToSlash(frel), spdxMarker, got, license))
			}
		}
		return nil
	})
	if err != nil {
		v = append(v, fmt.Sprintf("%s: read its files: %v", rel, err))
	}
	return v
}

// checkLicenseFile returns the violations of a root's license file: a plain file of the root,
// not a link, not METADATA, holding the text of the license METADATA declares.
func checkLicenseFile(dir, rel, name, license string) []string {
	if strings.Contains(name, "/") || strings.Contains(name, `\`) || name == "METADATA" || !licenseDocument.MatchString(name) || sourceExtension.MatchString(name) {
		return []string{fmt.Sprintf("%s/METADATA: license_file %q is not a license file of the root", rel, name)}
	}
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return []string{fmt.Sprintf("%s: license file %s is missing, empty or not a plain file", rel, name)}
	}
	want, ok := licenseText[license]
	if !ok {
		return nil // the license itself is reported
	}
	text, err := os.ReadFile(path)
	if err != nil {
		return []string{fmt.Sprintf("%s: read license file %s: %v", rel, name, err)}
	}
	if !bytes.Contains(text, []byte(want)) {
		return []string{fmt.Sprintf("%s: license file %s does not hold the text of %s", rel, name, license)}
	}
	return nil
}

// namesRoot reports whether the notices file has a line that is the root's path, alone or
// followed by spaces.
func namesRoot(notices []byte, rel string) bool {
	for _, line := range strings.Split(string(notices), "\n") {
		if strings.TrimRight(line, " \t\r") == rel {
			return true
		}
	}
	return false
}

// readMetadata reads the top-level "key: value" lines of a METADATA file. Indented lines and
// lines without a colon belong to the free-form part and are not keys.
func readMetadata(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read METADATA: %w", err)
	}
	defer f.Close()
	meta := map[string]string{}
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := s.Text()
		if line == "" || line[0] == ' ' || line[0] == '\t' {
			continue
		}
		k, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if _, dup := meta[k]; dup {
			return nil, fmt.Errorf("METADATA gives %q twice", k)
		}
		meta[k] = strings.TrimSpace(val)
	}
	if err := s.Err(); err != nil {
		return nil, fmt.Errorf("read METADATA: %w", err)
	}
	return meta, nil
}

// spdxOf returns the expression of every SPDX line of a file.
func spdxOf(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return spdxExpressions(data), nil
}

// spdxExpressions returns the expression of every SPDX line in data.
func spdxExpressions(data []byte) []string {
	var ids []string
	for _, line := range strings.Split(string(data), "\n") {
		if m := spdxLine.FindStringSubmatch(line); m != nil {
			ids = append(ids, strings.TrimSpace(m[1]))
		}
	}
	return ids
}

// strayLicenses returns the files outside every root that carry another project's license
// text, or an SPDX identifier other than OwnLicense: code copied in without its root.
func strayLicenses(repo string, roots []string) ([]string, error) {
	var v []string
	err := filepath.WalkDir(repo, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(repo, path)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if slices.Contains(skippedDirs, d.Name()) || slices.Contains(roots, rel) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || isLicenseDocument(d.Name()) {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.IndexByte(data, 0) >= 0 {
			return nil // binary
		}
		for _, m := range foreignMarkers {
			if bytes.Contains(data, []byte(m)) {
				v = append(v, fmt.Sprintf("%s: carries %q outside a third-party root", rel, m))
				return nil
			}
		}
		for _, id := range spdxExpressions(data) {
			if id != OwnLicense {
				v = append(v, fmt.Sprintf("%s: %s %s outside a third-party root", rel, spdxMarker, id))
				return nil
			}
		}
		if m := licenseHeader.FindSubmatch(data); m != nil {
			v = append(v, fmt.Sprintf("%s: a License: %s header outside a third-party root", rel, m[1]))
		}
		return nil
	})
	return v, err
}

// isLicenseDocument reports whether a file name is a license or notice file, which carries
// license text by design.
func isLicenseDocument(name string) bool {
	return name == NoticesFile || (licenseDocument.MatchString(name) && !sourceExtension.MatchString(name))
}
