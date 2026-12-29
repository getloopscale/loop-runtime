// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/internal/cishards"
	"github.com/getloopscale/loop-runtime/infra/tests/internal/dockertest"
)

// OpenBao answers 405 to generate-root unless a listener allows it, so once the ceremony has
// revoked the root token the recovery keys could not produce another (#573). Run for real, as
// the audit trail is: the script an operator runs, against the listeners staging and production
// render. The test's vault has no KMS, so its unseal keys play the recovery keys.
func TestOpenBaoRecoveryKeysProduceARootToken(t *testing.T) {
	dockertest.Require(t)
	server := startAuditedServer(t)
	server.must("bao", "token", "revoke", "-self")

	recoverToken := func(keys ...string) (string, string, error) {
		file := filepath.Join(t.TempDir(), "root-token")
		cmd := exec.Command("bash", "../../scripts/openbao/root-token-from-recovery-keys.sh", file)
		cmd.Env = append(os.Environ(), "OPENBAO_EXEC=docker exec -i "+server.name)
		cmd.Stdin = strings.NewReader(strings.Join(keys, "\n") + "\n")
		out, err := cmd.CombinedOutput()
		token, _ := os.ReadFile(file)
		for _, secret := range append([]string{strings.TrimSpace(string(token))}, keys...) {
			if secret != "" && strings.Contains(string(out), secret) {
				t.Errorf("the script printed a token or a key")
			}
		}
		return strings.TrimSpace(string(token)), string(out), err
	}

	if token, out, err := recoverToken(server.keys[0]); err == nil || token != "" {
		t.Fatalf("one key of a quorum of two gave a token (err %v):\n%s", err, out)
	}
	// The attempt above must not stand in the way of this one.
	token, out, err := recoverToken(server.keys[0], server.keys[2])
	if err != nil {
		t.Fatalf("a quorum of keys gave no root token: %v\n%s", err, out)
	}
	recovered := auditedServer{t: t, name: server.name, token: token}
	if got := recovered.must("bao", "token", "lookup", "-format=json"); !regexp.MustCompile(`"policies": \[\s*"root"\s*\]`).MatchString(got) {
		t.Errorf("the recovered token is not a root token: %s", got)
	}

	// The check every staging deploy runs passes here, and leaves no token behind.
	init, err := json.Marshal(map[string][]string{"recovery_keys_b64": server.keys})
	if err != nil {
		t.Fatal(err)
	}
	initFile := filepath.Join(t.TempDir(), "init.json")
	if err := os.WriteFile(initFile, init, 0o600); err != nil {
		t.Fatal(err)
	}
	accessors := func() string { return recovered.must("bao", "list", "-format=json", "auth/token/accessors") }
	before := accessors()
	check := exec.Command("bash", "../../staging/openbao-recovery-check.sh")
	check.Env = append(os.Environ(), "OPENBAO_EXEC=docker exec -i "+server.name, "OPENBAO_INIT_FILE="+initFile)
	if out, err := check.CombinedOutput(); err != nil {
		t.Errorf("openbao-recovery-check.sh: %v\n%s", err, out)
	}
	if after := accessors(); after != before {
		t.Errorf("the check left a token behind: accessors %s before, %s after", before, after)
	}

	// Only from inside the pod: the listener other clusters reach keeps refusing.
	if out, err := server.exec("bao", "operator", "generate-root", "-status"); err == nil || !strings.Contains(out, "405") {
		t.Errorf("the public listener answers generate-root (err %v): %s", err, out)
	}
}

// Staging proves the way back on every deploy with keys its host holds. Nowhere else may a
// deploy reach the recovery keys: whoever runs it could then make itself root of the vault
// (#573). A new file that handles them fails here until someone decides it belongs.
func TestOnlyStagingDeploysReachTheRecoveryKeys(t *testing.T) {
	allowed := map[string]string{
		"infra/scripts/openbao/init-ceremony.sh":                 "creates the keys, by hand, once",
		"infra/scripts/openbao/root-token-from-recovery-keys.sh": "reads them from an operator's standard input",
		"infra/staging/openbao-recovery-check.sh":                "staging's own proof",
		"taskfiles/staging.yml":                                  "runs staging's proof",
	}
	root := repoRoot(t)
	// Initialises the vault of a real AWS environment: run once, on its own. It may store the
	// keys it has just been given, and neither read them back nor be a step of another script.
	const initialiser = "infra/preprod/openbao-init.sh"
	handles := regexp.MustCompile(`(?i)recovery[_-]?keys|openbao-recovery|generate-root`)
	reads := regexp.MustCompile(`get-secret-value|GetSecretValue|resolve:secretsmanager`)
	calls := regexp.MustCompile(`^((ba)?sh |exec |source |\. )?\S*openbao-init\.sh\b`)
	list := exec.Command("git", "-C", root, "ls-files", "-z", "--", ".github", "Taskfile.yml", "taskfiles", "infra", "charts", "cmd")
	out, err := list.Output()
	if err != nil {
		t.Fatalf("list the repository's files: %v", err)
	}
	found := map[string]bool{}
	for _, file := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		// A package's CI shard list (infra/tests/internal/cishards) names the package's
		// tests, this one among them, and runs nothing.
		if strings.HasSuffix(file, "_test.go") || strings.HasSuffix(file, ".md") ||
			strings.HasSuffix(file, "/"+cishards.ListFile) {
			continue
		}
		content, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			continue // a symlink to a directory, or a file deleted from the working tree
		}
		for _, line := range strings.Split(string(content), "\n") {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "#") || strings.HasPrefix(code, "//") {
				continue
			}
			if calls.MatchString(code) {
				t.Errorf("%s initialises OpenBao as one of its steps: %s", file, code)
			}
			if file == initialiser {
				if reads.MatchString(code) {
					t.Errorf("%s reads a secret, and may only write one: %s", file, code)
				}
				continue
			}
			if !handles.MatchString(code) {
				continue
			}
			found[file] = true
			if allowed[file] == "" {
				t.Errorf("%s handles OpenBao's recovery keys: %s", file, code)
			}
		}
	}
	for file := range allowed {
		if !found[file] {
			t.Errorf("%s no longer handles the recovery keys: take it off the list", file)
		}
	}
}
