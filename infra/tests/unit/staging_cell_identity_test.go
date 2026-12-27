// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// How staging gives OpenBao the keys of each cluster's JWT mount, for the cells' delivery
// identity (#1094): infra/staging/cell-identity.sh, run by infra/staging/openbao.sh.

package unit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cellIdentityCommands: OpenBao on the secrets cluster mounts what $STUB/mounts holds; each
// cluster X publishes the keys $STUB/jwks-X and the issuer https://X.example. A write to a
// mount's config is kept in $STUB/written-<mount> (arguments, then stdin after the token line),
// and the first line of every bao call's stdin, the token, in $STUB/tokens.
var cellIdentityCommands = map[string]string{
	"kubectl": `echo "kubectl $*" >>"$STUB/calls"
ctx=""; [[ "$1" == --context ]] && ctx=$2
case "$*" in
  # The named contexts first, then many more: a reader that stops at its match (grep -q) closes
  # the pipe while kubectl still writes, as a kubeconfig with many contexts does.
  *"config get-contexts -o name"*) printf 'core\ncell-0\ncell-1\nsecrets\n'; seq -f 'other-%g' 1 200000 ;;
  *"exec -i -c openbao openbao-0"*)
    IFS= read -r token; echo "$token" >>"$STUB/tokens"
    case "$*" in
      *" auth list -format=json"*) cat "$STUB/mounts" ;;
      *" write auth/"*/config*)
        mount=$(sed -E 's|.* write auth/([^/]+)/config.*|\1|' <<<"$*")
        { echo "$*"; cat; } >"$STUB/written-$mount" ;;
      *) echo "unexpected bao call: $*" >&2; exit 99 ;;
    esac ;;
  *"get --raw /openid/v1/jwks"*) cat "$STUB/jwks-$ctx" ;;
  *"get --raw /.well-known/openid-configuration"*) echo "{\"issuer\":\"https://$ctx.example\"}" ;;
  *"get nodes"*) if [[ "$ctx" == core ]]; then echo 10.40.1.5; else echo 10.40.0.9; fi ;;
  *"get secret openbao-tls"*) printf '%s' "$(printf -- '-----BEGIN CERTIFICATE-----\nopenbao-ca-body\n-----END CERTIFICATE-----\n' | base64 -w0)" ;;
  *"create namespace "*) printf 'kind: Namespace\nname: %s\n' "$(sed -E 's/.*create namespace ([^ ]+).*/\1/' <<<"$*")" ;;
  *"create secret generic openbao-ca"*)
    file=$(sed -E 's/.*--from-file=ca.crt=([^ ]+).*/\1/' <<<"$*")
    printf 'kind: Secret\nname: openbao-ca\nnamespace: %s\nca.crt: %s\n' "$(sed -E 's/.* -n ([^ ]+) .*/\1/' <<<"$*")" "$(cat "$file")" ;;
  *"apply -f -"*) cat >>"$STUB/applied-$ctx" ;;
  *) echo "unexpected kubectl $*" >&2; exit 99 ;;
esac
`,
	// The keys of a set as jwks-pem prints them: one block per line of the set, its text as body.
	"ops": `[[ "$1" == jwks-pem ]] || exit 2
while IFS= read -r key || [ -n "$key" ]; do printf -- '-----BEGIN PUBLIC KEY-----\n%s\n-----END PUBLIC KEY-----\n' "$key"; done
`,
}

const cellIdentityMounts = `{"approle/": {"type": "approle"}, "jwt-core/": {"type": "jwt"}, "jwt-cell-1/": {"type": "jwt"}, "token/": {"type": "token"}}`

func runCellIdentity(t *testing.T, environment, mounts string) (clusterStub, string, error) {
	t.Helper()
	s := newClusterStub(t, cellIdentityCommands, map[string]string{
		"environment.yaml": environment, "mounts": mounts,
		"jwks-core": "core-key\ncore-next-key", "jwks-cell-1": "cell-1-key", "jwks-cell-0": "cell-0-key",
	})
	out, err := s.run("cell-identity.sh",
		"CELL_IDENTITY_ENVIRONMENT_FILE="+filepath.Join(s.dir, "environment.yaml"),
		"LOOP_RUNTIME_OPS="+filepath.Join(s.dir, "bin", "ops"))
	return s, out, err
}

func (s clusterStub) file(name string) string {
	b, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		return ""
	}
	return string(b)
}

func TestStagingGivesEachJWTMountTheKeysAndIssuerOfItsOwnCluster(t *testing.T) {
	s, out, err := runCellIdentity(t, "cellIdentity:\n  enabled: true\n  cells: [cell-1]\n  gatewayPort: 8443\n  gatewayNodePort: 30843\n", cellIdentityMounts)
	if err != nil {
		t.Fatalf("cell-identity.sh: %v\n%s", err, out)
	}
	// cell-1 reaches core's cell gateway through core's nodes, under the name the gateway's
	// certificate carries (loop-runtime-cell-gateway.loop-runtime-system.svc).
	gateway := s.file("applied-cell-1")
	if i := strings.Index(gateway, "name: loop-runtime-cell-gateway"); i < 0 {
		t.Errorf("cell-1 gets no loop-runtime-cell-gateway Service:\n%s", gateway)
	} else {
		gateway = gateway[i:]
		for _, want := range []string{"namespace: loop-runtime-system", "port: 8443", "targetPort: 30843", "kind: EndpointSlice",
			"kubernetes.io/service-name: loop-runtime-cell-gateway", `addresses: ["10.40.1.5"]`, "port: 30843"} {
			if !strings.Contains(gateway, want) {
				t.Errorf("cell-1's way to the gateway lacks %q:\n%s", want, gateway)
			}
		}
		// kube-proxy matches the Service's port to the EndpointSlice's by name.
		if strings.Count(gateway, "- name: cell-gateway\n") != 2 {
			t.Errorf("the Service and the EndpointSlice do not both name their port cell-gateway:\n%s", gateway)
		}
		if strings.Contains(gateway, "10.40.0.9") {
			t.Errorf("cell-1's way to the gateway points at the secrets cluster's nodes:\n%s", gateway)
		}
	}
	for cluster, other := range map[string]string{"core": "cell-1-key", "cell-1": "core-key"} {
		written := s.file("written-jwt-" + cluster)
		if !strings.Contains(written, "bound_issuer=https://"+cluster+".example") {
			t.Errorf("jwt-%s is not bound to %s's issuer:\n%s", cluster, cluster, written)
		}
		if !strings.Contains(written, "jwt_validation_pubkeys=-") || !strings.Contains(written, "BEGIN PUBLIC KEY-----\n"+cluster+"-key\n") {
			t.Errorf("jwt-%s does not get %s's keys on stdin:\n%s", cluster, cluster, written)
		}
		if strings.Contains(written, other) {
			t.Errorf("jwt-%s got another cluster's key:\n%s", cluster, written)
		}
	}
	// OpenBao reads jwt_validation_pubkeys as a list separated by commas: a cluster that
	// publishes two keys (a rotation) sends two entries, not one value of two PEM blocks.
	core := s.file("written-jwt-core")
	if !strings.Contains(core, "-----END PUBLIC KEY-----,-----BEGIN PUBLIC KEY-----\ncore-next-key") {
		t.Errorf("jwt-core does not get core's two keys as two entries of the list:\n%s", core)
	}
	if s.file("written-jwt-cell-0") != "" || strings.Contains(s.calls(), "--context cell-0") {
		t.Errorf("cell-0, which the environment does not name, was touched:\n%s", s.calls())
	}
	for _, token := range strings.Fields(s.file("tokens")) {
		if token != "root-token-of-the-test" {
			t.Errorf("a bao call got %q as its token line, want the root token on stdin", token)
		}
	}
	if strings.Contains(s.calls(), "root-token-of-the-test") {
		t.Errorf("the root token is on a command line:\n%s", s.calls())
	}
	applied := s.file("applied-cell-1")
	for _, want := range []string{"kind: Service", "name: openbao", "namespace: secrets-system", "kind: EndpointSlice",
		"kubernetes.io/service-name: openbao", `addresses: ["10.40.0.9"]`, "port: 30200"} {
		if !strings.Contains(applied, want) {
			t.Errorf("cell-1 does not get %q pointing at OpenBao:\n%s", want, applied)
		}
	}
	if strings.Contains(s.file("applied-core"), "kind: Service") {
		t.Error("core's openbao Service is openbao.sh's; cell-identity.sh applied one too")
	}
	// The CA of OpenBao's server certificate, which each cluster's cert-manager Vault Issuer
	// trusts it by, from the secrets cluster's openbao-tls.
	for _, cluster := range []string{"core", "cell-1"} {
		// A rebuilt cell has no loop-runtime-system until its own sync, which comes later.
		applied := s.file("applied-" + cluster)
		ns, secret := strings.Index(applied, "kind: Namespace\nname: loop-runtime-system\n"), strings.Index(applied, "kind: Secret\nname: openbao-ca")
		if ns < 0 || secret < ns {
			t.Errorf("%s: namespace loop-runtime-system is not applied before the Secret:\n%s", cluster, applied)
		}
		if !strings.Contains(s.file("applied-"+cluster), "kind: Secret\nname: openbao-ca\nnamespace: loop-runtime-system\nca.crt: -----BEGIN CERTIFICATE-----\nopenbao-ca-body\n") {
			t.Errorf("%s does not get loop-runtime-system/openbao-ca with OpenBao's CA:\n%s", cluster, s.file("applied-"+cluster))
		}
	}
}

func TestStagingFailsWhenACellOfTheEnvironmentHasNoJWTMount(t *testing.T) {
	s, out, err := runCellIdentity(t, "cellIdentity:\n  enabled: true\n  cells: [cell-1]\n",
		`{"jwt-core/": {"type": "jwt"}, "jwt-cell-1/": {"type": "kubernetes"}}`)
	if err == nil {
		t.Fatalf("cell-identity.sh succeeded without a JWT mount for cell-1:\n%s", out)
	}
	if !strings.Contains(out, "jwt-cell-1") {
		t.Errorf("the failure does not name the missing mount:\n%s", out)
	}
	if s.file("written-jwt-core") != "" {
		t.Error("a mount was written before every mount was found")
	}
}

func TestStagingLeavesOpenBaoAloneWhenTheCellIdentityIsOff(t *testing.T) {
	s, out, err := runCellIdentity(t, "cellIdentity:\n  enabled: false\n", cellIdentityMounts)
	if err != nil {
		t.Fatalf("cell-identity.sh: %v\n%s", err, out)
	}
	if calls := s.calls(); calls != "" {
		t.Errorf("with the identity off, it ran:\n%s", calls)
	}
}

// An environment file yq cannot read fails the deploy; it never reads as the identity off.
func TestStagingFailsWhenTheEnvironmentCannotBeRead(t *testing.T) {
	for name, environment := range map[string]string{"not YAML": "cellIdentity: [unclosed\n", "absent": ""} {
		t.Run(name, func(t *testing.T) {
			s := newClusterStub(t, cellIdentityCommands, map[string]string{"mounts": cellIdentityMounts})
			file := filepath.Join(s.dir, "environment.yaml")
			if environment != "" {
				if err := os.WriteFile(file, []byte(environment), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			out, err := s.run("cell-identity.sh", "CELL_IDENTITY_ENVIRONMENT_FILE="+file, "LOOP_RUNTIME_OPS="+filepath.Join(s.dir, "bin", "ops"))
			if err == nil {
				t.Fatalf("cell-identity.sh succeeded with an environment it cannot read:\n%s", out)
			}
			if strings.Contains(out, "cellIdentity is off") {
				t.Errorf("an unreadable environment reads as the identity off:\n%s", out)
			}
		})
	}
}
