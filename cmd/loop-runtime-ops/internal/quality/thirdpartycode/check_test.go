// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package thirdpartycode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/licenseclassifier/v2/assets"
)

// The license markers are built so that this file does not match the repository's own check.
var (
	spdx       = "SPDX-License-" + "Identifier: "
	apacheText = "Licensed under the Apache " + "License, Version 2.0"
)

const goodMetadata = `name: example
url: https://example.com/example
version: v1.0.0
commit: 0123456789abcdef0123456789abcdef01234567
license: Apache-2.0
license_file: LICENSE
copyright: Copyright The Example Authors

copied:
  copy/copy.go
    from pkg/x/x.go
`

// tree writes files, relative to a new directory, and returns it. A tree with no notices file
// gets one that names mod/third_party/example.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	if _, ok := files[NoticesFile]; !ok {
		files[NoticesFile] = "mod/third_party/example\n"
	}
	for name, body := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// corpusText is a file of the classifier's own license corpus.
func corpusText(path string) string {
	b, err := assets.ReadLicenseFile(path)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// The full texts of three licenses: Apache-2.0 as a root carries it, and two others.
var (
	apacheLicense = corpusText("License/Apache-2.0/pristine.txt")
	mitLicense    = corpusText("License/MIT/pristine.txt")
	gplLicense    = corpusText("License/GPL-3.0/license.txt")
)

// good is a repository with one well-formed root and code of its own.
func good() map[string]string {
	return map[string]string{
		"mod/third_party/example/LICENSE":      apacheLicense,
		"mod/third_party/example/METADATA":     goodMetadata,
		"mod/third_party/example/copy/copy.go": "// " + spdx + "Apache-2.0\r\n\n/*\nCopyright The Example Authors.\n\n" + apacheText + "\n*/\n\npackage copy\n",
		"mod/own.go":                           "// " + spdx + OwnLicense + "\n\npackage mod\n",
		"web/own.css":                          "/* " + spdx + OwnLicense + " */\nbody {}\n",
	}
}

func TestAWellFormedRootAndOwnCodePass(t *testing.T) {
	o := Check(Config{Root: tree(t, good())})
	if !o.Pass {
		t.Fatalf("violations: %v", o.Violations)
	}
	if len(o.Roots) != 1 || o.Roots[0] != "mod/third_party/example" {
		t.Fatalf("roots = %v, want [mod/third_party/example]", o.Roots)
	}
}

func TestARepositoryWithNoCopiedCodeNeedsNoNotices(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "own.go"), []byte("// "+spdx+OwnLicense+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if o := Check(Config{Root: root}); !o.Pass {
		t.Fatalf("violations: %v", o.Violations)
	}
}

func TestEachBrokenRuleIsReported(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(map[string]string)
		want   string
	}{
		{"a METADATA key is missing", func(f map[string]string) {
			f["mod/third_party/example/METADATA"] = strings.Replace(goodMetadata, "url: https://example.com/example\n", "", 1)
		}, `no "url"`},
		{"the license is copyleft", func(f map[string]string) {
			f["mod/third_party/example/METADATA"] = strings.Replace(goodMetadata, "license: Apache-2.0", "license: GPL-3.0-only", 1)
		}, `license "GPL-3.0-only" is not one of`},
		{"the commit is abbreviated", func(f map[string]string) {
			f["mod/third_party/example/METADATA"] = strings.Replace(goodMetadata, "0123456789abcdef0123456789abcdef01234567", "0123456", 1)
		}, "not a full 40-character commit id"},
		{"a key is given twice", func(f map[string]string) {
			f["mod/third_party/example/METADATA"] = goodMetadata + "license: MIT\n"
		}, `gives "license" twice`},
		{"the license file is missing", func(f map[string]string) {
			delete(f, "mod/third_party/example/LICENSE")
		}, "license file LICENSE is missing, empty or not a plain file"},
		{"the license file is empty", func(f map[string]string) {
			f["mod/third_party/example/LICENSE"] = ""
		}, "license file LICENSE is missing, empty or not a plain file"},
		{"the license file is outside the root", func(f map[string]string) {
			f["mod/third_party/example/METADATA"] = strings.Replace(goodMetadata, "license_file: LICENSE", "license_file: ../LICENSE", 1)
		}, "is not a license file of the root"},
		{"a copied Go file has no SPDX line", func(f map[string]string) {
			f["mod/third_party/example/copy/copy.go"] = "package copy\n"
		}, "copy.go: no SPDX"},
		{"a copied Go file names another license", func(f map[string]string) {
			f["mod/third_party/example/copy/copy.go"] = "// " + spdx + "MIT\n\npackage copy\n"
		}, "MIT, and the root's METADATA says Apache-2.0"},
		{"the notices file does not name the root", func(f map[string]string) {
			f[NoticesFile] = "something else\n"
		}, "THIRD_PARTY_NOTICES does not name this root"},
		// tree writes a notices file; this case removes it after.
		{"the notices file is missing", func(map[string]string) {}, "read THIRD_PARTY_NOTICES"},
		{"a child of third_party has no METADATA", func(f map[string]string) {
			delete(f, "mod/third_party/example/METADATA")
		}, "mod/third_party/example: read METADATA"},
		{"a directory outside third_party has METADATA and no license", func(f map[string]string) {
			f["charts/vendored/METADATA"] = goodMetadata
			f[NoticesFile] = "mod/third_party/example\ncharts/vendored\n"
		}, "charts/vendored: license file LICENSE is missing, empty or not a plain file"},
		{"another project's license text sits outside a root", func(f map[string]string) {
			f["mod/copied.go"] = "/*\n" + apacheText + "\n*/\npackage mod\n"
		}, `mod/copied.go: carries "Licensed under the Apache ` + "License\""},
		{"an MIT grant sits outside a root", func(f map[string]string) {
			f["web/vendor.js"] = "// Permission is hereby granted, " + "free of charge, to any person\n"
		}, "web/vendor.js: carries"},
		{"a BSD grant sits outside a root", func(f map[string]string) {
			f["mod/bsd.go"] = "// Redistribution and use in source and binary " + "forms, with or without\n"
		}, "mod/bsd.go: carries"},
		{"the license file holds another text", func(f map[string]string) {
			f["mod/third_party/example/LICENSE"] = "placeholder\n"
		}, "license file LICENSE does not hold the full text of Apache-2.0"},
		{"the license file holds the title and a grant line only", func(f map[string]string) {
			f["mod/third_party/example/LICENSE"] = "Apache License\n" + apacheText + "\n"
		}, "license file LICENSE does not hold the full text of Apache-2.0"},
		{"the license file holds the first half of the license", func(f map[string]string) {
			f["mod/third_party/example/LICENSE"] = apacheLicense[:len(apacheLicense)/2]
		}, "license file LICENSE does not hold the full text of Apache-2.0"},
		{"the license file stops before its last section", func(f map[string]string) {
			f["mod/third_party/example/LICENSE"] = apacheLicense[:strings.Index(apacheLicense, "9. Accepting Warranty")]
		}, "license file LICENSE does not hold the full text of Apache-2.0"},
		{"the license file holds another license", func(f map[string]string) {
			f["mod/third_party/example/LICENSE"] = mitLicense
		}, "license file LICENSE does not hold the full text of Apache-2.0"},
		{"the license file holds a second license", func(f map[string]string) {
			f["mod/third_party/example/LICENSE"] = apacheLicense + "\n\n" + gplLicense
		}, "license file LICENSE also holds GPL-3.0"},
		{"the license file has a lowercase name the image builds drop", func(f map[string]string) {
			f["mod/third_party/example/license"] = apacheLicense
			f["mod/third_party/example/METADATA"] = strings.Replace(goodMetadata, "license_file: LICENSE", "license_file: license", 1)
		}, `license_file "license" is not a license file of the root`},
		{"the license file is markdown, which .dockerignore drops", func(f map[string]string) {
			f["mod/third_party/example/LICENSE.md"] = apacheLicense
			f["mod/third_party/example/METADATA"] = strings.Replace(goodMetadata, "license_file: LICENSE", "license_file: LICENSE.md", 1)
		}, `license_file "LICENSE.md" is not a license file of the root`},
		{"a copied Go file has CRLF line endings and names another license", func(f map[string]string) {
			f["mod/third_party/example/copy/copy.go"] = "// " + spdx + "MIT\r\n\r\npackage copy\r\n"
		}, "MIT, and the root's METADATA says Apache-2.0"},
		{"a foreign SPDX line with CRLF sits outside a root", func(f map[string]string) {
			f["mod/crlf.go"] = "// " + spdx + "MIT\r\npackage mod\r\n"
		}, "mod/crlf.go: " + spdx + "MIT outside"},
		{"a second SPDX declaration on the same line names another license", func(f map[string]string) {
			f["mod/own.go"] = "/* " + spdx + OwnLicense + " */ /* " + spdx + "GPL-3.0-only */\npackage mod\n"
		}, "mod/own.go: " + spdx + "GPL-3.0-only outside"},
		{"the license file has a suffix .dockerignore drops", func(f map[string]string) {
			f["mod/third_party/example/LICENSE.log"] = apacheLicense
			f["mod/third_party/example/METADATA"] = strings.Replace(goodMetadata, "license_file: LICENSE", "license_file: LICENSE.log", 1)
		}, `license_file "LICENSE.log" is not a license file of the root`},
		{"a template named like a license sits outside a root", func(f map[string]string) {
			f["charts/x/templates/NOTICE.tpl"] = "{{/* " + spdx + "MIT */}}\n"
		}, "charts/x/templates/NOTICE.tpl: " + spdx + "MIT outside"},
		{"an ES module named like a license sits outside a root", func(f map[string]string) {
			f["web/LICENSE.mjs"] = "// " + spdx + "MIT\n"
		}, "web/LICENSE.mjs: " + spdx + "MIT outside"},
		{"the license file is METADATA", func(f map[string]string) {
			f["mod/third_party/example/METADATA"] = strings.Replace(goodMetadata, "license_file: LICENSE", "license_file: METADATA", 1)
		}, `license_file "METADATA" is not a license file of the root`},
		{"the copyright is missing", func(f map[string]string) {
			f["mod/third_party/example/METADATA"] = strings.Replace(goodMetadata, "copyright: Copyright The Example Authors\n", "", 1)
		}, `no "copyright"`},
		{"the copied list is missing", func(f map[string]string) {
			f["mod/third_party/example/METADATA"] = goodMetadata[:strings.Index(goodMetadata, "copied:")]
		}, `no "copied"`},
		{"the notices file names the root only as part of a longer path", func(f map[string]string) {
			f[NoticesFile] = "mod/third_party/example-old\n"
		}, "THIRD_PARTY_NOTICES does not name this root"},
		{"a copied Go file carries a second SPDX line", func(f map[string]string) {
			f["mod/third_party/example/copy/copy.go"] = "// " + spdx + "Apache-2.0\n// " + spdx + "GPL-3.0-only\n\npackage copy\n"
		}, "GPL-3.0-only, and the root's METADATA says Apache-2.0"},
		{"a copied Go file carries a compound SPDX expression", func(f map[string]string) {
			f["mod/third_party/example/copy/copy.go"] = "// " + spdx + "Apache-2.0 AND GPL-3.0-only\n\npackage copy\n"
		}, "Apache-2.0 AND GPL-3.0-only, and the root's METADATA says Apache-2.0"},
		{"a parenthesized SPDX expression sits outside a root", func(f map[string]string) {
			f["web/dual.js"] = "// " + spdx + "(MIT OR Apache-2.0)\n"
		}, "web/dual.js: SPDX-License-" + "Identifier: (MIT OR Apache-2.0) outside"},
		{"a source file named like a license sits outside a root", func(f map[string]string) {
			f["mod/license.go"] = "// " + spdx + "MIT\npackage mod\n"
		}, "mod/license.go: SPDX-License-" + "Identifier: MIT outside"},
		{"a License: header sits outside a root", func(f map[string]string) {
			f["crds/rollouts.yaml"] = "# Source: https://example.com/crd.yaml\n# Lic" + "ense: Apache-2.0. Unmodified below this header.\napiVersion: v1\n"
		}, "crds/rollouts.yaml: a License: Apache-2.0 header outside a third-party root"},
		{"another SPDX identifier sits outside a root", func(f map[string]string) {
			f["db/001.up.sql"] = "-- " + spdx + "Apache-2.0\n"
		}, "db/001.up.sql: " + spdx + "Apache-2.0 outside a third-party root"},
		{"a second SPDX line in an own file names another license", func(f map[string]string) {
			f["mod/own.go"] = "// " + spdx + OwnLicense + "\n// " + spdx + "MIT\n"
		}, "mod/own.go: " + spdx + "MIT outside"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := good()
			tc.change(files)
			root := tree(t, files)
			if tc.name == "the notices file is missing" {
				if err := os.Remove(filepath.Join(root, NoticesFile)); err != nil {
					t.Fatal(err)
				}
			}
			o := Check(Config{Root: root})
			if o.Pass {
				t.Fatalf("passed; want a violation containing %q", tc.want)
			}
			if !anyContains(o.Violations, tc.want) {
				t.Fatalf("violations %v; want one containing %q", o.Violations, tc.want)
			}
		})
	}
}

func TestLicenseFilesAndSkippedDirectoriesAreNotScanned(t *testing.T) {
	files := good()
	files["mod/LICENSE"] = apacheText + "\n"
	files["web/COPYING.txt"] = apacheText + "\n"
	files["web/node_modules/pkg/index.js"] = "// " + spdx + "MIT\n"
	files[".git/objects/x"] = apacheText + "\n"
	if o := Check(Config{Root: tree(t, files)}); !o.Pass {
		t.Fatalf("violations: %v", o.Violations)
	}
}

func TestABinaryFileIsNotScanned(t *testing.T) {
	files := good()
	files["assets/logo.png"] = "\x89PNG\x00" + apacheText
	if o := Check(Config{Root: tree(t, files)}); !o.Pass {
		t.Fatalf("violations: %v", o.Violations)
	}
}

func anyContains(list []string, want string) bool {
	for _, s := range list {
		if strings.Contains(s, want) {
			return true
		}
	}
	return false
}

func TestALicenseFileThatIsALinkFails(t *testing.T) {
	files := good()
	delete(files, "mod/third_party/example/LICENSE")
	files["LICENSE"] = apacheLicense
	root := tree(t, files)
	if err := os.Symlink("../../../LICENSE", filepath.Join(root, "mod/third_party/example/LICENSE")); err != nil {
		t.Fatal(err)
	}
	o := Check(Config{Root: root})
	if o.Pass || !anyContains(o.Violations, "license file LICENSE is missing, empty or not a plain file") {
		t.Fatalf("violations %v; want the link refused", o.Violations)
	}
}

func TestLicenseDocumentsWithASuffixAreNotScanned(t *testing.T) {
	files := good()
	files["web/LICENSE-MIT"] = "// " + spdx + "MIT\n"
	files["vendor/yaml/LICENSE.libyaml"] = apacheText + "\n"
	files["web/NOTICE.txt"] = apacheText + "\n"
	if o := Check(Config{Root: tree(t, files)}); !o.Pass {
		t.Fatalf("violations: %v", o.Violations)
	}
}
