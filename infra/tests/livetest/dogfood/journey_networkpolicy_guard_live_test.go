// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// NetworkPolicy guard: on every cell, the NetworkPolicies the operator writes in a tenant
// namespace carry the label of the controller that owns them, and an identity of the tenant
// that RBAC lets edit NetworkPolicies can neither change nor delete them, while it still
// edits its own and the operator still corrects the platform's. The journey uses a
// namespace of its own with the tenant label, and asks the API server with server-side dry
// runs: nothing it asks to change is stored.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=networkpolicy-guard
package dogfood

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	networkPolicyGuardName = "loop-runtime-protect-platform-networkpolicies"
	managedByLabelKey      = "runtime.getloopscale.com/managed-by"
	// The identity the operator writes the cells with (infra/helmfile/scripts/lib/scoped-kubeconfig.sh).
	cellOperatorUser = "system:serviceaccount:loop-runtime-system:loop-runtime-ctrl-runtime"
)

// guardFixture is a deny-all as the operator writes it, a policy of the tenant's own, and a
// ServiceAccount whose Role grants what an Enterprise plan grants on NetworkPolicies.
const guardFixture = `apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: deny-all
  labels: {runtime.getloopscale.com/managed-by: environment-controller}
spec:
  podSelector: {}
  policyTypes: [Ingress, Egress]
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: tenant-own
spec:
  podSelector: {matchLabels: {app: web}}
  policyTypes: [Ingress]
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: tenant-writer
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: tenant-writer
rules:
- apiGroups: [networking.k8s.io]
  resources: [networkpolicies]
  verbs: [get, list, create, update, patch, delete]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: tenant-writer
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: tenant-writer}
subjects:
- {kind: ServiceAccount, name: tenant-writer}
`

// openPolicy is the change a tenant would make to deny-all: it no longer selects any pod.
const openPolicy = `{"spec":{"podSelector":{"matchLabels":{"none":"none"}}}}`

var _ = Describe("NetworkPolicy guard", Label("live", "dogfood", "networkpolicy-guard"), Ordered, func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Minute)
		DeferCleanup(func() { cancel() })
		Expect(CellContexts()).ToNot(BeEmpty(), "set %s to the kubectl contexts of the cells", CellContextsEnv)
	})

	It("labels the operator's policies in every tenant namespace", func() {
		for _, cell := range CellContexts() {
			out, err := HostKubectl(ctx, "--context", cell, "get", "networkpolicy", "-A",
				"--field-selector", "metadata.name=deny-all",
				"-o", `jsonpath={range .items[*]}{.metadata.namespace}{" "}{.metadata.labels.runtime\.getloopscale\.com/managed-by}{"\n"}{end}`)
			Expect(err).ToNot(HaveOccurred(), "%s: list deny-all policies", cell)
			tenants := 0
			for _, line := range strings.Split(out, "\n") {
				namespace, owner, _ := strings.Cut(strings.TrimSpace(line), " ")
				if !strings.HasPrefix(namespace, "loop-runtime-tn-") {
					continue
				}
				tenants++
				Expect(owner).To(BeElementOf("environment-controller", "preview-controller"),
					"%s: deny-all in %s carries no owner label", cell, namespace)
			}
			By(fmt.Sprintf("%s: %d tenant namespaces, each deny-all labelled", cell, tenants))
		}
	})

	It("keeps a tenant identity from changing or deleting them on every cell", func() {
		for _, cell := range CellContexts() {
			policy, err := HostKubectl(ctx, "--context", cell, "get", "validatingadmissionpolicy", networkPolicyGuardName, "-o", "jsonpath={.spec.failurePolicy}")
			Expect(err).ToNot(HaveOccurred(), "%s: read %s", cell, networkPolicyGuardName)
			Expect(strings.TrimSpace(policy)).To(Equal("Fail"), "%s: %s must fail closed", cell, networkPolicyGuardName)

			suffix, err := NewSecretValue()
			Expect(err).ToNot(HaveOccurred())
			namespace := "validate-npguard-" + strings.ToLower(suffix[:8])
			_, err = HostKubectl(ctx, "--context", cell, "create", "namespace", namespace)
			Expect(err).ToNot(HaveOccurred(), "%s: create %s", cell, namespace)
			DeferCleanup(func() {
				cleanup, done := context.WithTimeout(context.Background(), time.Minute)
				defer done()
				if _, err := HostKubectl(cleanup, "--context", cell, "delete", "namespace", namespace, "--wait=false"); err != nil {
					GinkgoWriter.Printf("cleanup: delete namespace %s on %s: %v\n", namespace, cell, err)
				}
			})
			_, err = HostKubectl(ctx, "--context", cell, "label", "namespace", namespace, managedByLabelKey+"=environment-controller")
			Expect(err).ToNot(HaveOccurred(), "%s: label %s as a tenant namespace", cell, namespace)
			out, err := createFixture(ctx, cell, namespace, guardFixture)
			Expect(err).ToNot(HaveOccurred(), "%s: create the fixture: %s", cell, out)

			tenant := "system:serviceaccount:" + namespace + ":tenant-writer"
			for _, attempt := range [][]string{
				{"patch", "networkpolicy", "deny-all", "--type=merge", "-p", openPolicy},
				{"label", "networkpolicy", "deny-all", managedByLabelKey + "-"},
				{"delete", "networkpolicy", "deny-all"},
			} {
				out, err := asUser(ctx, cell, namespace, tenant, attempt...)
				By(fmt.Sprintf("%s: tenant %s deny-all: %s", cell, attempt[0], truncate(out, 300)))
				Expect(err).To(HaveOccurred(), "%s: the tenant could %s deny-all", cell, attempt[0])
				Expect(out).To(ContainSubstring(networkPolicyGuardName), "%s: the refusal of %s must name the policy", cell, attempt[0])
			}

			// RBAC grants the edit: the tenant's own policy changes and goes.
			for _, attempt := range [][]string{
				{"patch", "networkpolicy", "tenant-own", "--type=merge", "-p", openPolicy},
				{"delete", "networkpolicy", "tenant-own"},
			} {
				out, err := asUser(ctx, cell, namespace, tenant, attempt...)
				Expect(err).ToNot(HaveOccurred(), "%s: the tenant could not %s its own policy: %s", cell, attempt[0], out)
			}

			// The operator corrects the policies it owns.
			out, err = asUser(ctx, cell, namespace, cellOperatorUser, "patch", "networkpolicy", "deny-all", "--type=merge", "-p", openPolicy)
			Expect(err).ToNot(HaveOccurred(), "%s: the operator could not correct deny-all: %s", cell, out)
		}
	})
})

// dryRunless creates the fixture for real: it is the namespace's starting state.
func createFixture(ctx context.Context, cell, namespace, manifest string) (string, error) {
	return kubectlStdin(ctx, manifest, "--context", cell, "-n", namespace, "create", "-f", "-")
}

// asUser asks, as user and with a server-side dry run, for a change in namespace.
func asUser(ctx context.Context, cell, namespace, user string, args ...string) (string, error) {
	full := append([]string{"--context", cell, "-n", namespace, "--as", user}, args...)
	full = append(full, "--dry-run=server")
	return kubectlStdin(ctx, "", full...)
}

// kubectlStdin runs kubectl with stdin and returns what it printed, stdout and stderr.
func kubectlStdin(ctx context.Context, stdin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "kubectl", args...) //nolint:gosec // the journey's own context, namespace and objects
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	return string(out), err
}
