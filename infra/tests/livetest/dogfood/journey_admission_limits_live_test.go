// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Admission limits: every cell refuses a pod in a tenant namespace that no CPU, memory or
// ephemeral storage limit bounds, and the policy that refuses it fails closed
// (getloopscale/loop-runtime#674). In a real tenant namespace the operator's LimitRange
// fills in missing limits first, so the journey uses a namespace of its own that carries
// the tenant label and no LimitRange, and asks the API server with a server-side dry run:
// nothing is created.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=admission-limits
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
	limitsPolicyName   = "loop-runtime-require-resource-limits"
	registryPolicyName = "loop-runtime-restrict-image-registries"
)

// unboundedPod is a pod with CPU and memory limits and no ephemeral storage limit. %s is
// its image, named so that the cell's registry policy admits it: a dry run pulls nothing.
const unboundedPod = `apiVersion: v1
kind: Pod
metadata:
  name: unbounded
spec:
  securityContext: {runAsNonRoot: true, runAsUser: 1000, seccompProfile: {type: RuntimeDefault}}
  containers:
  - name: app
    image: %s
    securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
    resources: {limits: {cpu: 100m, memory: 64Mi}}
`

var _ = Describe("Admission limits", Label("live", "dogfood", "admission-limits"), Ordered, func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Minute)
		DeferCleanup(func() { cancel() })
		Expect(CellContexts()).ToNot(BeEmpty(), "set %s to the kubectl contexts of the cells", CellContextsEnv)
	})

	It("refuses an unbounded pod in a tenant namespace on every cell, and fails closed", func() {
		for _, cell := range CellContexts() {
			policy, err := HostKubectl(ctx, "--context", cell, "get", "validatingadmissionpolicy", limitsPolicyName, "-o", "jsonpath={.spec.failurePolicy}")
			Expect(err).ToNot(HaveOccurred(), "%s: read %s", cell, limitsPolicyName)
			Expect(strings.TrimSpace(policy)).To(Equal("Fail"), "%s: %s must fail closed", cell, limitsPolicyName)

			suffix, err := NewSecretValue()
			Expect(err).ToNot(HaveOccurred())
			namespace := "validate-admission-" + strings.ToLower(suffix[:8])
			_, err = HostKubectl(ctx, "--context", cell, "create", "namespace", namespace)
			Expect(err).ToNot(HaveOccurred(), "%s: create %s", cell, namespace)
			DeferCleanup(func() {
				cleanup, done := context.WithTimeout(context.Background(), time.Minute)
				defer done()
				if _, err := HostKubectl(cleanup, "--context", cell, "delete", "namespace", namespace, "--wait=false"); err != nil {
					GinkgoWriter.Printf("cleanup: delete namespace %s on %s: %v\n", namespace, cell, err)
				}
			})
			_, err = HostKubectl(ctx, "--context", cell, "label", "namespace", namespace,
				"runtime.getloopscale.com/managed-by=environment-controller")
			Expect(err).ToNot(HaveOccurred(), "%s: label %s as a tenant namespace", cell, namespace)

			// The other policies of the cell must have nothing to refuse, or the refusal
			// names them instead (seen on staging: the registry policy answered first).
			registryRule, err := HostKubectl(ctx, "--context", cell, "get", "validatingadmissionpolicy", registryPolicyName,
				"-o", "jsonpath={.spec.validations[0].expression}", "--ignore-not-found")
			Expect(err).ToNot(HaveOccurred(), "%s: read %s", cell, registryPolicyName)
			image := AllowedImagePrefix(registryRule) + "admission-limits/pause:3.10"
			out, err := dryRunCreate(ctx, cell, namespace, fmt.Sprintf(unboundedPod, image))
			By(fmt.Sprintf("%s: dry run of a pod without an ephemeral storage limit: %s", cell, truncate(out, 300)))
			Expect(err).To(HaveOccurred(), "%s: a pod without an ephemeral storage limit was admitted", cell)
			Expect(out).To(ContainSubstring(limitsPolicyName), "%s: the refusal must name the policy", cell)
			Expect(out).To(ContainSubstring("ephemeral-storage"), "%s: the refusal must name the missing limit", cell)
		}
	})
})

// dryRunCreate asks the API server to admit a manifest without storing it, and returns what
// kubectl printed.
func dryRunCreate(ctx context.Context, cell, namespace, manifest string) (string, error) {
	cmd := exec.CommandContext(ctx, "kubectl", "--context", cell, "-n", namespace, "create", "--dry-run=server", "-f", "-") //nolint:gosec // the journey's own context and namespace
	cmd.Stdin = strings.NewReader(manifest)
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	return string(out), err
}
