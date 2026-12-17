// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Policy probes: on every cluster, every running pod that a NetworkPolicy restricts on
// ingress and that the kubelet probes over the network is Ready and does not restart. When a
// cluster starts enforcing NetworkPolicy (getloopscale/infra-modules#66), a policy that drops
// the kubelet's probes turns these pods NotReady, or restarts them on a liveness probe, and
// nothing else in the run names the policy. AWS documents that strict mode admits the node's
// address for kubelet probes; the clusters run standard mode, and this journey is what shows
// the probes still pass there.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=policy-probes
package dogfood

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// policyProbesReadyTimeout covers a pod that a deploy has just rolled.
	policyProbesReadyTimeout = 3 * time.Minute
	// policyProbesRestartWindow is longer than three liveness periods of the platform's
	// probes (10 to 20 s, failure threshold 3), so a liveness probe the network drops
	// restarts its container within it.
	policyProbesRestartWindow = 90 * time.Second
)

var _ = Describe("Policy probes", Label("live", "dogfood", "policy-probes"), Ordered, func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 8*time.Minute)
		DeferCleanup(func() { cancel() })
		Expect(ClusterContexts()).ToNot(BeEmpty(), "set %s to the kubectl contexts of every cluster", ClusterContextsEnv)
	})

	read := func(cluster string) []ProbedPodUnderPolicy {
		GinkgoHelper()
		pods, err := HostKubectl(ctx, "--context", cluster, "get", "pods", "-A", "-o", "json")
		Expect(err).ToNot(HaveOccurred(), "%s: read the pods", cluster)
		policies, err := HostKubectl(ctx, "--context", cluster, "get", "networkpolicies", "-A", "-o", "json")
		Expect(err).ToNot(HaveOccurred(), "%s: read the NetworkPolicies", cluster)
		probed, err := ProbedPodsUnderPolicy([]byte(pods), []byte(policies))
		Expect(err).ToNot(HaveOccurred(), "%s", cluster)
		return probed
	}

	It("keeps every probed pod a NetworkPolicy restricts Ready, with no restart, on every cluster", func() {
		before := map[string]int32{}
		seen := 0
		for _, cluster := range ClusterContexts() {
			Expect(WaitFor(ctx, cluster+": every probed pod a NetworkPolicy restricts is Ready", policyProbesReadyTimeout, 10*time.Second, func(context.Context) (bool, string) {
				var notReady []string
				for _, pod := range read(cluster) {
					if !pod.Ready {
						notReady = append(notReady, pod.String())
					}
				}
				return len(notReady) == 0, "not Ready: " + strings.Join(notReady, "; ")
			})).To(Succeed())
			for _, pod := range read(cluster) {
				before[cluster+" "+pod.Namespace+"/"+pod.Name] = pod.Restarts
				seen++
			}
		}
		By(fmt.Sprintf("%d probed pods under an ingress policy across %v", seen, ClusterContexts()))
		Expect(seen).To(BeNumerically(">", 0), "no probed pod under an ingress policy on any cluster: the journey would prove nothing")

		time.Sleep(policyProbesRestartWindow)

		var restarted []string
		for _, cluster := range ClusterContexts() {
			for _, pod := range read(cluster) {
				if count, ok := before[cluster+" "+pod.Namespace+"/"+pod.Name]; ok && pod.Restarts > count {
					restarted = append(restarted, fmt.Sprintf("%s %s, from %d", cluster, pod, count))
				}
			}
		}
		Expect(restarted).To(BeEmpty(), "probed pods under an ingress policy restarted within %s", policyProbesRestartWindow)
	})
})
