// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

package dogfood

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/alertsignals"
)

// metricsStoreEnv is the Prometheus every staging cluster writes to.
const metricsStoreEnv = "LOOP_RUNTIME_DOGFOOD_METRICS_STORE_URL"

// Every alert that reaches a person reads series that something exports (#552, #556). 26 of
// 56 critical ones did not: they looked like coverage and could never fire.
var _ = Describe("Alerts have a signal", Label("live", "dogfood", "alert-signals"), func() {
	It("finds every series an alert reads in the metrics store", func() {
		store := os.Getenv(metricsStoreEnv)
		Expect(store).ToNot(BeEmpty(), "%s is not set", metricsStoreEnv)

		rulesDir := filepath.Join(GinkgoT().TempDir(), "rules")
		render := exec.Command("python3", "-I", "../../../staging/metrics-store/render_rules.py", rulesDir)
		out, err := render.CombinedOutput()
		Expect(err).ToNot(HaveOccurred(), "%s", out)
		rules, err := alertsignals.Load(rulesDir)
		Expect(err).ToNot(HaveOccurred())

		unseen, err := unseenWithVolumeStats(unseenOnStaging, os.Getenv(VolumeStatsEnv))
		Expect(err).ToNot(HaveOccurred())
		unseen, err = withFirstEventCounters(unseen)
		Expect(err).ToNot(HaveOccurred())
		unseen, err = withBarrierServed(unseen, barrierRegistrationsFile)
		Expect(err).ToNot(HaveOccurred())
		// The cells the registry writer's alerts cover are the ones deployed with a writer, as
		// the tenant operator's factory reads them on core, not what the environment's values say.
		core := os.Getenv(CoreContextEnv)
		Expect(core).ToNot(BeEmpty(), "set %s: the cells that have a registry writer are read on core", CoreContextEnv)
		cells, err := PlatformCells(context.Background(), HostKubectl, core)
		Expect(err).ToNot(HaveOccurred())
		unseen, err = withRegistryWriterCells(unseen, RegistryWriterCells(cells))
		Expect(err).ToNot(HaveOccurred())

		query := alertsignals.PrometheusQuery(&http.Client{Timeout: 30 * time.Second}, store)
		// An exporter the deploy just added is first scraped up to a minute after it starts.
		Eventually(func(g Gomega, ctx context.Context) {
			absent, stale, running, err := alertsignals.Find(ctx, rules, query, unseen)
			g.Expect(err).ToNot(HaveOccurred())
			// Gomega cuts a long value short, and the cut would hide the last alerts.
			lines := make([]string, 0, len(absent))
			for _, a := range absent {
				lines = append(lines, a.String())
			}
			g.Expect(lines).To(HaveLen(0), "these alerts cannot fire, because nothing exports what they read:\n%s", strings.Join(lines, "\n"))
			g.Expect(stale).To(BeEmpty(), "no alert reads these any more: remove them from unseenOnStaging")
			g.Expect(running).To(BeEmpty(), "the component these entries call disabled runs now, so remove them:\n%s", strings.Join(running, "\n"))
		}).WithContext(context.Background()).WithTimeout(5 * time.Minute).WithPolling(20 * time.Second).Should(Succeed())
	})
})
