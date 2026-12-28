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

// unseenOnStaging lists what an alert reads and a healthy staging does not export.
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
	`vault_audit_device_write_failures_total`: {
		Reason:   "Promtail counts a failure once it reads one, and OpenBao's audit devices fail no write on a healthy staging",
		Evidence: `vault_audit_log_request_count{type="success"}`,
	},
	`kube_pod_container_status_waiting_reason{reason="CrashLoopBackOff"}`: {
		Reason:   "kube-state-metrics exports a reason only while a container waits for it",
		Evidence: `kube_pod_container_status_restarts_total`,
	},
	`kube_pod_container_status_last_terminated_reason{reason="OOMKilled"}`: {
		Reason:   "kube-state-metrics exports it only while a container's last end was a kill over its memory limit",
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
	`loop_runtime_build_tenant_backpressure_total`: {
		Reason:   "labelled by tenant, so the series starts when a tenant first reaches its build limit",
		Evidence: `loop_runtime_builds_total{status="succeeded"}`,
	},
	`loop_runtime_domain_tls_expiry_days`: {
		Reason:   "set only for a custom domain whose certificate ends within 30 days",
		Evidence: `loop_runtime_domain_health_checker_errors_total{check="tls_expiry"}`,
	},
	`loop_runtime_operator_reconcile_errors_total`: {
		Reason:   "labelled by error type, so the series starts at an operator's first error",
		Evidence: `loop_runtime_operator_reconcile_total`,
	},
	`argo_workflows_k8s_request_total{status_code="403"}`: {
		Reason:   "the series starts at the first request the API server refuses",
		Evidence: `argo_workflows_k8s_request_total{status_code="200"}`,
	},
	`apiserver_validating_admission_policy_check_total{policy="loop-runtime-protect-platform-deletes",enforcement_action="deny"}`: {
		Reason:   "the delete guardrail warns on staging, and the series starts at the first delete it denies",
		Evidence: `apiserver_cel_compilation_duration_seconds_count{cluster="core"}`,
	},
	`policy_controller_request_count{admission_allowed="false"}`: {
		Reason:   "the series starts at the first pod the webhook refuses",
		Evidence: `policy_controller_request_count{admission_allowed!=""}`,
	},
	`argocd_app_info{health_status="Progressing"}`: {
		Reason:   "exists while an application is progressing",
		Evidence: `argocd_app_info`,
	},
	`kubelet_volume_stats_used_bytes{persistentvolumeclaim=~".*tempo.*"}`: {
		Reason:   "the kubelet measures CSI volumes such as EBS, and staging's are local-path",
		Evidence: `kubelet_running_pods{cluster="core"}`,
	},
	`kubelet_volume_stats_capacity_bytes{persistentvolumeclaim=~".*tempo.*"}`: {
		Reason:   "the kubelet measures CSI volumes such as EBS, and staging's are local-path",
		Evidence: `kubelet_running_pods{cluster="core"}`,
	},
}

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
