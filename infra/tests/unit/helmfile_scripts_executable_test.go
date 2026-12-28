// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// pathCall is a script named through a directory variable: $SCRIPT_DIR or $HERE is the
// calling script's own directory, $ROOT or $CHECKOUT the repository's root.
var pathCall = regexp.MustCompile(`"?\$\{?(SCRIPT_DIR|HERE|ROOT|CHECKOUT)\}?/([\w./-]+\.sh)"?`)

// commandStart is what may come before a word that is run as a command: the start of a line,
// a separator, a subshell, a keyword, or environment assignments for the command.
var commandStart = regexp.MustCompile(`(^|[;&|(]|\$\(|\b(then|do|else|exec|!))\s*([A-Za-z_][A-Za-z0-9_]*=("([^"$]|\$\{?[A-Za-z_][A-Za-z0-9_:-]*\}?)*"|([^\s"$(]|\$\{?[A-Za-z_][A-Za-z0-9_:-]*\}?)*)\s+)*$`)

// The scripts of infra/helmfile/scripts and infra/staging that run another by its path, not
// through bash, need that file executable: lib/registry-writer-kubeconfig.sh was not, and the
// staging rebuild failed at post-core with "Permission denied". The suites that run these
// scripts call them through bash with the lib scripts stubbed, so only this test sees it.
func TestEveryScriptRunByItsPathIsExecutable(t *testing.T) {
	root := repoRoot()
	checked := 0
	for _, tree := range []string{filepath.Join("infra", "helmfile", "scripts"), filepath.Join("infra", "staging")} {
		err := filepath.WalkDir(filepath.Join(root, tree), func(caller string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(caller, ".sh") {
				return err
			}
			raw, err := os.ReadFile(caller)
			if err != nil {
				return err
			}
			for _, line := range strings.Split(string(raw), "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "#") {
					continue
				}
				for _, m := range pathCall.FindAllStringSubmatchIndex(line, -1) {
					if !commandStart.MatchString(line[:m[0]]) {
						continue
					}
					base := root
					if v := line[m[2]:m[3]]; v == "SCRIPT_DIR" || v == "HERE" {
						base = filepath.Dir(caller)
					}
					rel := line[m[4]:m[5]]
					info, err := os.Stat(filepath.Join(base, rel))
					rel, _ = filepath.Rel(root, filepath.Join(base, rel))
					where, _ := filepath.Rel(root, caller)
					if err != nil {
						t.Errorf("%s runs %s, which does not exist", where, rel)
						continue
					}
					checked++
					if info.Mode()&0o111 == 0 {
						t.Errorf("%s runs %s by its path, and it is not executable", where, rel)
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if checked == 0 {
		t.Fatal("no script runs another by its path, so the patterns no longer match them")
	}
}

func TestAScriptRunThroughBashOrOnlyReadIsNotARunByItsPath(t *testing.T) {
	for _, line := range []string{
		`bash "$HERE/write-rules.sh" "$rules"`,
		`if [[ ! -f "$CHECKOUT/infra/staging/validate.sh" ]]; then`,
		`own="$CHECKOUT/infra/staging/deploy.sh"`,
		`cp "$HERE/load-rules.sh" "$bundle/"`,
		`on "$host" bash -s <"$HERE/zone-host.sh"`,
		`source "$SCRIPT_DIR/lib/common.sh"`,
		`    SANDBOX_DOCKER_HOST="$(bash "$ROOT/infra/staging/sandbox-docker.sh")" || fail "no daemon"`,
	} {
		m := pathCall.FindStringIndex(line)
		if m == nil || commandStart.MatchString(line[:m[0]]) {
			t.Errorf("taken as a run by its path: %s", line)
		}
	}
	for _, line := range []string{
		`  "$SCRIPT_DIR/lib/registry-writer-kubeconfig.sh" "$cell" >/dev/null`,
		`  KUBECTL_CONTEXT="$CORE_CONTEXT" ARGOCD_SHARD=0 "$SCRIPT_DIR/lib/argocd-register.sh" build`,
		`out="$("$HERE/probe.sh")"`,
		`check && "$ROOT/infra/staging/x.sh"`,
	} {
		m := pathCall.FindStringIndex(line)
		if m == nil || !commandStart.MatchString(line[:m[0]]) {
			t.Errorf("not taken as a run by its path: %s", line)
		}
	}
}
