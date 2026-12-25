// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// OpenBao provisioning: the OpenBao on the secrets cluster has what the platform reads from
// it. The Kubernetes auth mount of every cluster, the secret, transit, database and
// kubernetes engines, a transit key bootstrap that encrypts and decrypts, and an eso-read
// policy that cannot write. These were the live tests of pkg/vault, which no CI job could
// run (#1368).
//
// The journey acts as root, with the token of the init file LOOP_RUNTIME_DOGFOOD_OPENBAO_INIT_FILE
// names. The token goes to the server's pod on stdin and is never printed or put on a command line.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=openbao-provisioning
package dogfood

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// OpenBaoInitFileEnv names the init file of the environment's OpenBao, whose root_token the
// journey uses.
const OpenBaoInitFileEnv = "LOOP_RUNTIME_DOGFOOD_OPENBAO_INIT_FILE"

const (
	openBaoContext   = "secrets"
	openBaoNamespace = "secrets-system"
	openBaoPod       = "openbao-0"
)

// openBao runs `bao <args>` in the server's pod with token, which it reads from stdin.
func openBao(ctx context.Context, token string, args ...string) (string, error) {
	full := append([]string{"--context", openBaoContext, "-n", openBaoNamespace, "exec", "-i", openBaoPod, "-c", "openbao", "--",
		"sh", "-c", `read -r BAO_TOKEN && export BAO_TOKEN BAO_SKIP_VERIFY=true && exec bao "$@"`, "sh"}, args...)
	return kubectlStdin(ctx, token+"\n", full...)
}

func jsonKeys(out string) []string {
	var m map[string]json.RawMessage
	Expect(json.Unmarshal([]byte(out), &m)).To(Succeed(), "not a JSON object: %s", truncate(out, 300))
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

var _ = Describe("OpenBao provisioning", Label("live", "dogfood", "openbao-provisioning"), Ordered, func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
		root   string
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 3*time.Minute)
		DeferCleanup(func() { cancel() })
		path := os.Getenv(OpenBaoInitFileEnv)
		Expect(path).ToNot(BeEmpty(), "%s is not set", OpenBaoInitFileEnv)
		raw, err := os.ReadFile(path) //nolint:gosec // G304: the environment's own init file
		Expect(err).ToNot(HaveOccurred())
		var init struct {
			RootToken string `json:"root_token"`
		}
		Expect(json.Unmarshal(raw, &init)).To(Succeed(), "%s is not JSON", path)
		Expect(init.RootToken).ToNot(BeEmpty(), "%s holds no root_token", path)
		root = init.RootToken
	})

	It("has the Kubernetes auth mount of every cluster", func() {
		out, err := openBao(ctx, root, "auth", "list", "-format=json")
		Expect(err).ToNot(HaveOccurred(), truncate(out, 300))
		Expect(jsonKeys(out)).To(ContainElements("kubernetes/", "k8s-core/", "k8s-build/", "k8s-cell-0/", "k8s-cell-1/"))
	})

	It("has the secret, transit, database and kubernetes engines", func() {
		out, err := openBao(ctx, root, "secrets", "list", "-format=json")
		Expect(err).ToNot(HaveOccurred(), truncate(out, 300))
		Expect(jsonKeys(out)).To(ContainElements("secret/", "transit/", "database/", "kubernetes/"))
	})

	It("encrypts with the transit key bootstrap and decrypts back", func() {
		plaintext := base64.StdEncoding.EncodeToString([]byte("openbao-provisioning-" + time.Now().UTC().Format(time.RFC3339Nano)))
		out, err := openBao(ctx, root, "write", "-field=ciphertext", "transit/encrypt/bootstrap", "plaintext="+plaintext)
		Expect(err).ToNot(HaveOccurred(), truncate(out, 300))
		ciphertext := strings.TrimSpace(out)
		Expect(ciphertext).To(HavePrefix("vault:v"), "the ciphertext of transit/encrypt/bootstrap")

		out, err = openBao(ctx, root, "write", "-field=plaintext", "transit/decrypt/bootstrap", "ciphertext="+ciphertext)
		Expect(err).ToNot(HaveOccurred(), truncate(out, 300))
		Expect(strings.TrimSpace(out)).To(Equal(plaintext))
	})

	It("refuses a write outside eso-read to a token of that policy", func() {
		out, err := openBao(ctx, root, "token", "create", "-policy=eso-read", "-ttl=60s", "-no-default-policy", "-field=token")
		Expect(err).ToNot(HaveOccurred(), "create an eso-read token: %s", truncate(out, 300))
		child := strings.TrimSpace(out)
		DeferCleanup(func() { _, _ = openBao(context.Background(), root, "token", "revoke", child) })

		out, err = openBao(ctx, child, "kv", "put", "-mount=secret", "loop-runtime/validate/eso-read-denied", "value=denied")
		Expect(err).To(HaveOccurred(), "an eso-read token wrote a secret: %s", truncate(out, 300))
		Expect(out).To(ContainSubstring("permission denied"))
	})
})
