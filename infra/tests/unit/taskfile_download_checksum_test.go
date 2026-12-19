// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A download is a curl or wget call that writes what it fetched to a file. The staging host
// installs those files as root, so each one is checked against a SHA-256 pinned in the
// repository before it is used (#958). A checksum file fetched from the same release is not
// a pin: whoever can replace the binary can replace the sums next to it.

// download is one curl or wget call that writes to a file, in the order its script runs.
type download struct {
	line   int
	output string
	text   string
}

var (
	pinnedSHA256    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	taskVarRef      = regexp.MustCompile(`\{\{\s*\.([A-Za-z0-9_]+)\s*\}\}`)
	shellVarBraces  = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
	pipedIntoAShell = regexp.MustCompile(`\b(curl|wget)\b[^|]*\|\s*(sudo\s+)?(ba|z)?sh\b`)
)

// scriptLines joins the lines a backslash continues, so one command is one line.
func scriptLines(script string) []string {
	var lines []string
	var pending strings.Builder
	for _, raw := range strings.Split(script, "\n") {
		trimmed := strings.TrimRight(raw, " \t")
		if strings.HasSuffix(trimmed, `\`) {
			pending.WriteString(strings.TrimSuffix(trimmed, `\`))
			pending.WriteString(" ")
			continue
		}
		pending.WriteString(trimmed)
		lines = append(lines, pending.String())
		pending.Reset()
	}
	if pending.Len() > 0 {
		lines = append(lines, pending.String())
	}
	return lines
}

// normalizePath makes "$tmp/kind", "${tmp}/kind" and $tmp/kind compare equal.
func normalizePath(path string) string {
	path = strings.Trim(path, `"'`)
	return shellVarBraces.ReplaceAllString(path, `$$$1`)
}

// downloadOutput returns the file a curl or wget command writes to, or "" when it writes
// nowhere a later step could install from (stdout, /dev/null) or is not a download.
func downloadOutput(command string) string {
	fields := strings.Fields(command)
	for i, field := range fields {
		tool := filepath.Base(strings.Trim(field, `"'(`))
		if tool != "curl" && tool != "wget" {
			continue
		}
		// The short flag that names the output file: -o for curl, -O for wget.
		short := byte('o')
		if tool == "wget" {
			short = 'O'
		}
		for j := i + 1; j < len(fields); j++ {
			arg := fields[j]
			if arg == "|" || arg == "&&" || arg == ";" || arg == "||" {
				break
			}
			var value string
			switch {
			case arg == "--output" || arg == "--output-document":
				if j+1 < len(fields) {
					value = fields[j+1]
				}
			case strings.HasPrefix(arg, "--output=") || strings.HasPrefix(arg, "--output-document="):
				value = arg[strings.Index(arg, "=")+1:]
			case len(arg) > 1 && arg[0] == '-' && arg[1] != '-':
				at := strings.IndexByte(arg, short)
				if at < 0 {
					continue
				}
				if rest := arg[at+1:]; rest != "" {
					value = rest
				} else if j+1 < len(fields) {
					value = fields[j+1]
				}
			default:
				continue
			}
			value = strings.Trim(value, `"'`)
			if value == "" || value == "-" || value == "/dev/null" {
				return ""
			}
			return normalizePath(value)
		}
	}
	return ""
}

// downloadsIn lists the downloads of a script, in order.
func downloadsIn(lines []string) []download {
	var found []download
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if output := downloadOutput(line); output != "" {
			found = append(found, download{line: i, output: output, text: strings.TrimSpace(line)})
		}
	}
	return found
}

// checkedLater reports whether a line after the download runs sha256sum on its file with
// a hash the pinned function accepts.
func checkedLater(lines []string, d download, pinned func(line string) bool) bool {
	for _, line := range lines[d.line+1:] {
		if !strings.Contains(line, "sha256sum") {
			continue
		}
		normalized := shellVarBraces.ReplaceAllString(strings.ReplaceAll(line, `"`, ""), `$$$1`)
		if strings.Contains(normalized, d.output) && pinned(line) {
			return true
		}
	}
	return false
}

type taskfile struct {
	Vars  map[string]any `yaml:"vars"`
	Tasks map[string]struct {
		Vars map[string]any `yaml:"vars"`
		Cmds []any          `yaml:"cmds"`
	} `yaml:"tasks"`
}

// taskScript is every shell line a task runs, in order: a string cmd or the cmd of a map.
func taskScript(cmds []any) []string {
	var lines []string
	for _, cmd := range cmds {
		switch c := cmd.(type) {
		case string:
			lines = append(lines, scriptLines(c)...)
		case map[string]any:
			if s, ok := c["cmd"].(string); ok {
				lines = append(lines, scriptLines(s)...)
			}
		}
	}
	return lines
}

func TestEveryTaskfileDownloadIsCheckedAgainstAPinnedSHA256(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(repoRoot(), "taskfiles", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no taskfiles found")
	}
	downloads := 0
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var file taskfile
		if err := yaml.Unmarshal(raw, &file); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		name := filepath.Base(path)
		for taskName, task := range file.Tasks {
			// A hash is pinned when the check names a var of the task or of its taskfile
			// whose value is a SHA-256 written in the file.
			pinned := func(line string) bool {
				for _, ref := range taskVarRef.FindAllStringSubmatch(line, -1) {
					for _, vars := range []map[string]any{task.Vars, file.Vars} {
						if value, ok := vars[ref[1]].(string); ok && pinnedSHA256.MatchString(value) {
							return true
						}
					}
				}
				return false
			}
			lines := taskScript(task.Cmds)
			for _, line := range lines {
				if pipedIntoAShell.MatchString(line) {
					t.Errorf("%s task %s pipes a download into a shell: %s", name, taskName, strings.TrimSpace(line))
				}
			}
			for _, d := range downloadsIn(lines) {
				downloads++
				if !checkedLater(lines, d, pinned) {
					t.Errorf("%s task %s downloads %s with no later `sha256sum` check against a pinned {{.VAR}} SHA-256:\n  %s",
						name, taskName, d.output, d.text)
				}
			}
		}
	}
	// The emulator, its provisioner and kind are downloads; finding none means the parser
	// broke, not that the taskfiles stopped downloading.
	if downloads < 3 {
		t.Errorf("found %d downloads in the taskfiles, want at least 3", downloads)
	}
}

// The parser itself: each form a taskfile uses, and the calls that are not downloads.
func TestDownloadOutputRecognisesTheFileACommandWritesTo(t *testing.T) {
	for _, tc := range []struct{ command, want string }{
		{`curl -fsSLo "$tmp/kind" "https://example.invalid/kind"`, "$tmp/kind"},
		{`curl -fsSL -o "${TMP}" "https://example.invalid/x"`, "$TMP"},
		{`curl -fsSLo {{.EMULATOR_DIR}}/aws-emulator-fork-linux-x64 https://example.invalid/a`, "{{.EMULATOR_DIR}}/aws-emulator-fork-linux-x64"},
		{`curl -sSfL --retry 3 --output out.bin https://example.invalid/a`, "out.bin"},
		{`wget -qO /tmp/x https://example.invalid/x`, "/tmp/x"},
		{`wget -qO- http://localhost:4444/.well-known/openid-configuration`, ""},
		{`curl -fsS --max-time 3 -o /dev/null "http://127.0.0.1/v1/readyz"`, ""},
		{`curl -sf http://localhost:8080/api/v1/health`, ""},
		{`check "curl" "curl --version" "sudo apt install curl"`, ""},
	} {
		if got := downloadOutput(tc.command); got != tc.want {
			t.Errorf("downloadOutput(%q) = %q, want %q", tc.command, got, tc.want)
		}
	}
}
