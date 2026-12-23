// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package copyleftprograms is the gate that keeps known copyleft programs out of
// the images the platform builds and publishes.
//
// The go-licenses gate reads the Go module graph, so it never sees a program
// that a Dockerfile builds from source or copies from another image, nor an
// image the release publishes or an environment pins. MinIO's server and its
// client, mc, are AGPL-3.0 and reached the platform exactly that way (#1283).
// This gate reads those places instead:
//
//   - every Dockerfile in the repository, outside test fixtures;
//   - the image matrix of the release workflow;
//   - the platform image pins of every helmfile environment;
//   - the charts the helmfiles install.
//
// There is no allowlist: the owner's rule admits no GPL, LGPL, AGPL or BSL
// program in LoopScale, so a known one fails wherever it appears. A client
// library under a permissive license, such as minio-go (Apache-2.0), is not a
// program of the list and passes.
package copyleftprograms

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

// Program is a copyleft program the gate refuses, and how each place names it.
type Program struct {
	Name    string
	License string
	// Dockerfile matches a line of a Dockerfile that builds, fetches or copies it.
	Dockerfile []*regexp.Regexp
	// Image matches the name of an image that carries it, as the release
	// publishes it and an environment pins it.
	Image *regexp.Regexp
	// Chart matches the reference of a Helm chart that installs it.
	Chart *regexp.Regexp
}

// KnownPrograms are the copyleft programs the platform has carried or that an
// image is likely to pull in. Adding one needs only its patterns.
var KnownPrograms = []Program{
	{
		Name:    "MinIO server",
		License: "AGPL-3.0",
		Dockerfile: []*regexp.Regexp{
			regexp.MustCompile(`github\.com/minio/minio(\.git)?([^-\w.]|$)`),
			regexp.MustCompile(`(^|[\s/"=])minio/minio([:@\s"]|$)`),
			regexp.MustCompile(`\bminio server\b`),
			regexp.MustCompile(`dl\.min\.io/server/`),
			// The binary placed on the PATH, whatever it was copied from.
			regexp.MustCompile(`/(usr/(local/)?)?s?bin/minio(["'\s]|$)`),
			regexp.MustCompile(`^\s*(COPY|ADD)\s+(.*\s)?(\S*/)?minio\s+/(usr/(local/)?)?s?bin/?\s*$`),
		},
		Image: regexp.MustCompile(`(^|[-/])minio($|[-:@])`),
		Chart: regexp.MustCompile(`^minio/`),
	},
	{
		Name:    "MinIO client (mc)",
		License: "AGPL-3.0",
		Dockerfile: []*regexp.Regexp{
			regexp.MustCompile(`github\.com/minio/mc(\.git)?([^-\w.]|$)`),
			regexp.MustCompile(`(^|[\s/"=])minio/mc([:@\s"]|$)`),
			regexp.MustCompile(`dl\.min\.io/client/`),
			// The binary placed on the PATH, whatever it was copied from.
			regexp.MustCompile(`/(usr/(local/)?)?s?bin/mc(["'\s]|$)`),
			regexp.MustCompile(`^\s*(COPY|ADD)\s+(.*\s)?(\S*/)?mc\s+/(usr/(local/)?)?s?bin/?\s*$`),
		},
		Image: regexp.MustCompile(`(^|[-/])mc($|[-:@])`),
	},
}

// Config tells Check where to read.
type Config struct {
	Root     string
	Programs []Program // default KnownPrograms
}

// Outcome is the gate result.
type Outcome struct {
	Pass        bool
	Dockerfiles int
	Images      int
	Violations  []string
}

// Verdict is Pass when the check passed and Fail otherwise.
func (o Outcome) Verdict() verdict.Verdict { return verdict.FromPass(o.Pass) }

const (
	releaseWorkflow = ".github/workflows/release-artifacts.yml"
	environmentsDir = "infra/helmfile/environments"
	helmfilesDir    = "infra/helmfile"
)

var (
	matrixImageRe = regexp.MustCompile(`"image"\s*:\s*"([^"]+)"`)
	pinRe         = regexp.MustCompile(`^\s+(loopruntime-[a-z0-9-]+|loopedge)\s*:`)
	chartRe       = regexp.MustCompile(`^\s*chart:\s*["']?([^"'\s]+)`)
)

// Check reads every place a copyleft program can enter an image and reports
// each one it finds. It errors, rather than passing, when it finds no
// Dockerfile or no published image, because a scan that read nothing proves
// nothing.
func Check(cfg Config) (*Outcome, error) {
	programs := cfg.Programs
	if programs == nil {
		programs = KnownPrograms
	}
	out := &Outcome{}
	dockerfiles, err := findDockerfiles(cfg.Root)
	if err != nil {
		return nil, err
	}
	if len(dockerfiles) == 0 {
		return nil, fmt.Errorf("no Dockerfile found under %s", cfg.Root)
	}
	for _, df := range dockerfiles {
		if err := scanDockerfile(cfg.Root, df, programs, out); err != nil {
			return nil, err
		}
	}
	if err := scanReleaseMatrix(cfg.Root, programs, out); err != nil {
		return nil, err
	}
	if err := scanFiles(cfg.Root, environmentsDir, ".yaml", programs, out, scanPins); err != nil {
		return nil, err
	}
	if err := scanFiles(cfg.Root, helmfilesDir, ".gotmpl", programs, out, scanCharts); err != nil {
		return nil, err
	}
	sort.Strings(out.Violations)
	out.Pass = len(out.Violations) == 0
	return out, nil
}

func findDockerfiles(root string) ([]string, error) {
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "testdata", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if name := d.Name(); name == "Dockerfile" || strings.HasPrefix(name, "Dockerfile.") {
			found = append(found, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk %s: %w", root, err)
	}
	sort.Strings(found)
	return found, nil
}

func relative(root, path string) string {
	if rel, err := filepath.Rel(root, path); err == nil {
		return filepath.ToSlash(rel)
	}
	return path
}

func scanDockerfile(root, path string, programs []Program, out *Outcome) error {
	out.Dockerfiles++
	return eachLine(path, func(n int, line string) {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			return
		}
		for _, p := range programs {
			for _, re := range p.Dockerfile {
				if re.MatchString(line) {
					out.Violations = append(out.Violations, fmt.Sprintf("%s:%d: %s (%s): %s",
						relative(root, path), n, p.Name, p.License, strings.TrimSpace(line)))
					return
				}
			}
		}
	})
}

func scanReleaseMatrix(root string, programs []Program, out *Outcome) error {
	path := filepath.Join(root, releaseWorkflow)
	// #nosec G304 -- a fixed path under the configured repository root.
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read the release image matrix: %w", err)
	}
	seen := map[string]bool{}
	for _, m := range matrixImageRe.FindAllStringSubmatch(string(data), -1) {
		image := m[1]
		if seen[image] {
			continue
		}
		seen[image] = true
		out.Images++
		if p, ok := imageProgram(image, programs); ok {
			out.Violations = append(out.Violations, fmt.Sprintf("%s: the release publishes %s, which carries %s (%s)",
				releaseWorkflow, image, p.Name, p.License))
		}
	}
	if out.Images == 0 {
		return fmt.Errorf("%s: no published image found in the release matrix", releaseWorkflow)
	}
	return nil
}

func imageProgram(image string, programs []Program) (Program, bool) {
	for _, p := range programs {
		if p.Image != nil && p.Image.MatchString(image) {
			return p, true
		}
	}
	return Program{}, false
}

type lineScanner func(root, path string, n int, line string, programs []Program, out *Outcome)

func scanFiles(root, dir, suffix string, programs []Program, out *Outcome, scan lineScanner) error {
	entries, err := os.ReadDir(filepath.Join(root, dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), suffix) {
			continue
		}
		path := filepath.Join(root, dir, e.Name())
		if err := eachLine(path, func(n int, line string) { scan(root, path, n, line, programs, out) }); err != nil {
			return err
		}
	}
	return nil
}

func scanPins(root, path string, n int, line string, programs []Program, out *Outcome) {
	m := pinRe.FindStringSubmatch(line)
	if m == nil {
		return
	}
	if p, ok := imageProgram(m[1], programs); ok {
		out.Violations = append(out.Violations, fmt.Sprintf("%s:%d: the environment pins %s, which carries %s (%s)",
			relative(root, path), n, m[1], p.Name, p.License))
	}
}

func scanCharts(root, path string, n int, line string, programs []Program, out *Outcome) {
	m := chartRe.FindStringSubmatch(line)
	if m == nil {
		return
	}
	for _, p := range programs {
		if p.Chart != nil && p.Chart.MatchString(m[1]) {
			out.Violations = append(out.Violations, fmt.Sprintf("%s:%d: the helmfile installs chart %s, which runs %s (%s)",
				relative(root, path), n, m[1], p.Name, p.License))
			return
		}
	}
}

func eachLine(path string, fn func(n int, line string)) error {
	// #nosec G304 -- every path comes from a walk or listing of the configured root.
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	n := 0
	for scanner.Scan() {
		n++
		fn(n, scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return nil
}
