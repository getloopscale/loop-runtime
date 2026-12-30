// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Where argocd-secret comes from the secret store, External Secrets writes only its own keys
// into it: Argo CD keeps the tokens of its accounts in the same Secret
// (accounts.<name>.tokens), and an ExternalSecret that owned the whole Secret dropped
// loop-runtime-api's token on its first refresh, which left every API replica unready.

// argocdSecretRun runs one phase of bootstrap-aws-clusters.sh with ARGOCD_SECRET_FROM_STORE
// set, against a kubectl double that records its calls and answers from `state`:
//
//	secret=absent|present|owned  argocd-secret is missing, present, or held by an owner reference
//	token=<http code>            what argocd-server answers loop-runtime-api's token with
//	forward=late|silent|vanishing
//	                             the port-forward's log appears only after a while (the order
//	                             in which the backgrounded port-forward may open it), the
//	                             port-forward never announces a port, or the log is gone for the
//	                             script's first read of it alone (sed finds it missing right
//	                             after the script saw it there)
//
// It returns the kubectl calls, the curl calls and the error of the run.
func argocdSecretRun(t *testing.T, phase string, state map[string]string) (kubectl, curl []string, out string, runErr error) {
	t.Helper()
	root := t.TempDir()
	scripts := filepath.Join(root, "infra", "helmfile", "scripts")
	if err := os.MkdirAll(filepath.Join(scripts, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "cmd", "loop-runtime-ops"), 0o755); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "helmfile", "scripts", "bootstrap-aws-clusters.sh"))
	if err != nil {
		t.Fatal(err)
	}
	writeExec(t, filepath.Join(scripts, "bootstrap-aws-clusters.sh"), string(src))
	for _, name := range []string{"argocd-register.sh", "clustercredential-create.sh"} {
		writeExec(t, filepath.Join(scripts, "lib", name), "#!/usr/bin/env bash\n")
	}
	writeExec(t, filepath.Join(scripts, "lib", "scoped-kubeconfig.sh"), "#!/usr/bin/env bash\necho scoped >\"$3\"\n")

	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	kubectlLog := filepath.Join(root, "kubectl.log")
	curlLog := filepath.Join(root, "curl.log")
	refreshes := filepath.Join(root, "refreshes")
	writeExec(t, filepath.Join(bin, "kubectl"), `#!/usr/bin/env bash
echo "$*" >>`+kubectlLog+`
case "$*" in
  *"get statefulset argocd-application-controller"*) echo 3 ;;
  *"get secret argocd-secret -o jsonpath={.metadata.ownerReferences}"*)
    [[ "`+state["secret"]+`" == owned ]] && echo '[{"kind":"ExternalSecret","name":"argocd-secret"}]' ;;
  *"get secret argocd-secret"*) [[ "`+state["secret"]+`" != absent ]] || exit 1 ;;
  *"annotate externalsecret argocd-secret"*) echo refreshed >>`+refreshes+` ;;
  *"get externalsecret argocd-secret -o jsonpath={.status.refreshTime}"*)
    echo "2026-12-20T16:0$(wc -l <`+refreshes+` 2>/dev/null || echo 0):00Z" ;;
  *"get secret loop-runtime-api-tokens -o jsonpath={.data.argocd-token}"*) printf tok | base64 ;;
  *"port-forward"*)
    case "`+state["forward"]+`" in
      late)
        # The log is not there for the script's first reads, then appears with the port.
        out="$(readlink /proc/$$/fd/1)"; rm -f "$out"; sleep 3
        echo "Forwarding from 127.0.0.1:41234 -> 8080" >"$out"; sleep 30 ;;
      silent) sleep 30 ;;
      *) echo "Forwarding from 127.0.0.1:41234 -> 8080"; sleep 30 ;;
    esac ;;
  *) cat >/dev/null 2>&1 || true; echo apiVersion: v1 ;;
esac
`)
	if state["forward"] == "vanishing" {
		// The first sed of the log finds it gone, as one that a port-forward opens just then
		// would be, and the log comes back for the reads after.
		writeExec(t, filepath.Join(bin, "sed"), `#!/usr/bin/env bash
log="${@: -1}"
if [[ "$log" == */port-forward.log && ! -e `+filepath.Join(root, "vanished")+` ]]; then
  touch `+filepath.Join(root, "vanished")+`
  mv "$log" "$log.away"
  /usr/bin/env -i PATH=/usr/bin:/bin sed "$@"; rc=$?
  mv "$log.away" "$log"
  exit $rc
fi
PATH=/usr/bin:/bin exec sed "$@"
`)
	}
	writeExec(t, filepath.Join(bin, "curl"), "#!/usr/bin/env bash\necho \"$*\" >>"+curlLog+"\nprintf '%s' '"+state["token"]+"'\n")
	writeExec(t, filepath.Join(bin, "go"), "#!/usr/bin/env bash\nwhile [[ $# -gt 0 ]]; do if [[ $1 == -o ]]; then printf '#!/usr/bin/env bash\\n' >\"$2\"; chmod +x \"$2\"; fi; shift; done\n")

	cmd := exec.Command("bash", filepath.Join(scripts, "bootstrap-aws-clusters.sh"), phase)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "CELL_CONTEXTS=cell-0 cell-1",
		"ARGOCD_SECRET_FROM_STORE=true", "ESO_REFRESH_PAUSE_SECONDS=0", "ESO_REFRESH_ATTEMPTS=3", "PORT_FORWARD_WAIT_SECONDS=8")
	cmd.Stdin = strings.NewReader("")
	b, runErr := cmd.CombinedOutput()
	read := func(p string) []string {
		data, _ := os.ReadFile(p)
		if len(data) == 0 {
			return nil
		}
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	return read(kubectlLog), read(curlLog), string(b), runErr
}

func calledWith(calls []string, parts ...string) bool {
	for _, c := range calls {
		all := true
		for _, p := range parts {
			if !strings.Contains(c, p) {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}

// External Secrets merges into argocd-secret, and a merge needs the Secret to exist, so
// pre-core creates it, labelled for Argo CD, when it is missing.
func TestPreCoreCreatesArgoCDSecretForExternalSecretsToMergeInto(t *testing.T) {
	calls, _, out, err := argocdSecretRun(t, "pre-core", map[string]string{"secret": "absent"})
	if err != nil {
		t.Fatalf("pre-core: %v\n%s", err, out)
	}
	if !calledWith(calls, "-n argocd create secret generic argocd-secret") {
		t.Errorf("pre-core did not create argocd/argocd-secret; kubectl calls:\n%s", strings.Join(calls, "\n"))
	}
	if !calledWith(calls, "label secret argocd-secret", "app.kubernetes.io/part-of=argocd") {
		t.Errorf("argocd-secret is not labelled part-of=argocd, so Argo CD would not read it:\n%s", strings.Join(calls, "\n"))
	}
}

// An argocd-secret an ExternalSecret owned before keeps that owner reference, and deleting
// the ExternalSecret would delete the Secret with Argo CD's account tokens in it.
func TestPreCoreReleasesArgoCDSecretFromAnOwnerReference(t *testing.T) {
	calls, _, out, err := argocdSecretRun(t, "pre-core", map[string]string{"secret": "owned"})
	if err != nil {
		t.Fatalf("pre-core: %v\n%s", err, out)
	}
	if !calledWith(calls, "patch secret argocd-secret", `"remove"`, "/metadata/ownerReferences") {
		t.Errorf("the owner reference on argocd-secret stays; kubectl calls:\n%s", strings.Join(calls, "\n"))
	}
	if calledWith(calls, "create secret generic argocd-secret") {
		t.Error("pre-core created argocd-secret again over the one that exists")
	}
}

// After the argocd-token seed, post-core forces a refresh of argocd-secret's ExternalSecret
// and then checks that loop-runtime-api's token still authenticates against argocd-server.
func TestPostCoreFailsWhenARefreshOfArgoCDSecretVoidsTheAPIToken(t *testing.T) {
	calls, curl, out, err := argocdSecretRun(t, "post-core", map[string]string{"secret": "present", "token": "401"})
	if err == nil {
		t.Fatalf("post-core passed with a token argocd-server refuses after the refresh:\n%s", out)
	}
	if !calledWith(calls, "annotate externalsecret argocd-secret", "force-sync=") {
		t.Errorf("post-core did not force a refresh of argocd-secret:\n%s", strings.Join(calls, "\n"))
	}
	if !calledWith(curl, "/api/v1/applications") {
		t.Errorf("post-core did not try the token against argocd-server; curl calls: %v", curl)
	}
	if !strings.Contains(out, "no longer authenticates") {
		t.Errorf("the failure does not say what broke:\n%s", out)
	}
}

func TestPostCorePassesWhenTheAPITokenSurvivesARefreshOfArgoCDSecret(t *testing.T) {
	_, curl, out, err := argocdSecretRun(t, "post-core", map[string]string{"secret": "present", "token": "200"})
	if err != nil {
		t.Fatalf("post-core: %v\n%s", err, out)
	}
	for _, c := range curl {
		if strings.Contains(c, "tok") {
			t.Errorf("the token is on curl's command line: %q", c)
		}
	}
}

// The port-forward runs in the background, so its log may not exist yet when the script first
// reads it. The script waits for the port, as it waits for a log that is there but empty.
func TestPostCoreWaitsForAPortForwardWhoseLogAppearsLate(t *testing.T) {
	_, curl, out, err := argocdSecretRun(t, "post-core", map[string]string{"secret": "present", "token": "200", "forward": "late"})
	if err != nil {
		t.Fatalf("post-core with a port-forward log that appears late: %v\n%s", err, out)
	}
	if !calledWith(curl, "http://127.0.0.1:41234/api/v1/applications") {
		t.Errorf("post-core did not reach argocd-server on the forwarded port; curl calls: %v", curl)
	}
	if strings.Contains(out, "port-forward.log: No such file") {
		t.Errorf("post-core read the port-forward's log before it was there:\n%s", out)
	}
}

// The log can be missing between the script's look at it and its read: a missing log is read as
// empty, at any moment, and the wait goes on. A check before the read left that window open, and
// the run printed sed's error (seen once on the gate's runner).
func TestPostCoreReadsALogThatGoesAwayBetweenTwoLooksAsEmpty(t *testing.T) {
	_, curl, out, err := argocdSecretRun(t, "post-core", map[string]string{"secret": "present", "token": "200", "forward": "vanishing"})
	if err != nil {
		t.Fatalf("post-core with a port-forward log missing for one read: %v\n%s", err, out)
	}
	if len(curl) == 0 {
		t.Errorf("post-core asked argocd-server nothing:\n%s", out)
	}
	if strings.Contains(out, "port-forward.log: No such file") {
		t.Errorf("post-core printed the error of a read of a missing log:\n%s", out)
	}
}

// A port-forward that never announces a port fails post-core once the wait is over, and the
// failure says which wait ran out.
func TestPostCoreFailsClearlyWhenThePortForwardAnnouncesNoPort(t *testing.T) {
	_, curl, out, err := argocdSecretRun(t, "post-core", map[string]string{"secret": "present", "token": "200", "forward": "silent"})
	if err == nil {
		t.Fatalf("post-core passed with a port-forward that announced no port:\n%s", out)
	}
	if len(curl) != 0 {
		t.Errorf("post-core called argocd-server with no port: %v", curl)
	}
	if !strings.Contains(out, "announced no local port within 8s") {
		t.Errorf("the failure does not say the port-forward announced no port in time:\n%s", out)
	}
}
