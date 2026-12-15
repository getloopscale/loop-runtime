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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/alertsignals"
)

// metricsStoreEnv is the Prometheus every staging cluster writes to.
const metricsStoreEnv = "LOOP_RUNTIME_DOGFOOD_METRICS_STORE_URL"

// unseenOnStaging lists what a critical alert reads and a healthy staging never exports.
var unseenOnStaging = map[string]alertsignals.Unseen{
	`loop_runtime_builds_total{status="failed"}`: {
		Reason:   "labelled by tenant, so the series starts at a tenant's first failed build",
		Evidence: `loop_runtime_builds_total{status="succeeded"}`,
	},
	`loop_runtime_builds_total{status=~"failed|cancelled"}`: {
		Reason:   "labelled by tenant, so the series starts at a tenant's first failed build",
		Evidence: `loop_runtime_builds_total{status="succeeded"}`,
	},
	`loop_runtime_deploys_total{status="failed"}`: {
		Reason:   "labelled by tenant, so the series starts at a tenant's first failed deploy",
		Evidence: `loop_runtime_deploys_total{status="success"}`,
	},
	`loop_runtime_rollbacks_total`: {
		Reason:   "labelled by tenant, so the series starts at a tenant's first rollback",
		Evidence: `loop_runtime_deploys_total{status="success"}`,
	},
	`loop_runtime_rollbacks_total{status!="success"}`: {
		Reason:   "labelled by tenant, so the series starts at a tenant's first failed rollback",
		Evidence: `loop_runtime_deploys_total{status="success"}`,
	},
	`vault_audit_log_request_count{type="failure",path=~"auth/.+"}`: {
		Reason:   "Promtail counts an outcome once it reads one, and no login to OpenBao fails on a healthy staging",
		Evidence: `vault_audit_log_request_count{type="success"}`,
	},
	`vault_audit_log_response_count{response_type=~"permission.denied"}`: {
		Reason:   "Promtail counts an outcome once it reads one, and no policy denies a healthy staging",
		Evidence: `vault_audit_log_request_count{type="success"}`,
	},
	`kube_pod_container_status_waiting_reason{reason="CrashLoopBackOff"}`: {
		Reason:   "kube-state-metrics exports a reason only while a container waits for it",
		Evidence: `kube_pod_container_status_restarts_total`,
	},
	`velero_backup_last_successful_timestamp{job="velero",schedule="velero-loop-runtime-gitea-backup"}`: {
		Reason:   "the backup runs at 02:00 and the 06:00 rebuild starts Velero from nothing, so from noon on the last 6 hours hold no sample",
		Evidence: `velero_backup_last_successful_timestamp{job="velero",schedule="velero-loop-runtime-crds-backup"}`,
	},
	`velero_backup_last_successful_timestamp{job="velero",schedule="velero-loop-runtime-full-backup"}`: {
		Reason:   "the full backup runs on Sundays, and the nightly rebuild leaves most days without one",
		Evidence: `velero_backup_last_successful_timestamp{job="velero",schedule="velero-loop-runtime-crds-backup"}`,
	},
	`kubelet_volume_stats_available_bytes{namespace="loop-runtime-data-plane",persistentvolumeclaim=~"platform-postgres-.+"}`: {
		Reason:   "the kubelet measures CSI volumes such as EBS, and staging's are local-path",
		Evidence: `kubelet_running_pods{cluster="core"}`,
	},
	`kubelet_volume_stats_capacity_bytes{namespace="loop-runtime-data-plane",persistentvolumeclaim=~"platform-postgres-.+"}`: {
		Reason:   "the kubelet measures CSI volumes such as EBS, and staging's are local-path",
		Evidence: `kubelet_running_pods{cluster="core"}`,
	},
}

// Every critical alert reads series that something exports (#552). 26 of 56 did not: they
// looked like coverage and could never fire.
var _ = Describe("Critical alerts have a signal", Label("live", "dogfood", "alert-signals"), func() {
	It("finds every series a critical alert reads in the metrics store", func() {
		store := os.Getenv(metricsStoreEnv)
		Expect(store).ToNot(BeEmpty(), "%s is not set", metricsStoreEnv)

		rulesDir := filepath.Join(GinkgoT().TempDir(), "rules")
		render := exec.Command("python3", "-I", "../../../staging/metrics-store/render_rules.py", rulesDir)
		out, err := render.CombinedOutput()
		Expect(err).ToNot(HaveOccurred(), "%s", out)
		rules, err := alertsignals.Load(rulesDir)
		Expect(err).ToNot(HaveOccurred())

		query := alertsignals.PrometheusQuery(&http.Client{Timeout: 30 * time.Second}, store)
		// An exporter the deploy just added is first scraped up to a minute after it starts.
		Eventually(func(g Gomega, ctx context.Context) {
			absent, stale, err := alertsignals.Find(ctx, rules, query, unseenOnStaging)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(absent).To(BeEmpty(), "these critical alerts cannot fire: nothing exports what they read")
			g.Expect(stale).To(BeEmpty(), "no critical alert reads these any more: remove them from unseenOnStaging")
		}).WithContext(context.Background()).WithTimeout(5 * time.Minute).WithPolling(20 * time.Second).Should(Succeed())
	})
})
