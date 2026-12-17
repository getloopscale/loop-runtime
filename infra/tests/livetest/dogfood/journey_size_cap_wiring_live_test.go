// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Size cap wiring: the cheap checks, after every deploy, that the size cap of customer
// databases (getloopscale/loop-databases#18) has what it needs. The cap itself, a database
// filled past it and the three webhooks, is the db-size-cap journey of the nightly run.
//   - the tenant cluster keeps loopscale.read_only_reason settable by the provisioner: its
//     PostgresParameterGrant is Ready;
//   - loopdatabases runs its sweep, and the cluster's Prometheus scrapes it: its sweep counter
//     is in the metrics store;
//   - the sweep reaches the API: no plan limits call and no size notice failed in the last
//     five minutes, waited for up to eight so a failure during the deploy clears.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=size-cap-wiring
package dogfood

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/alertsignals"
)

const (
	readOnlyReasonParameter = "loopscale.read_only_reason"
	provisionerRole         = "loopdatabases_provisioner"
	// wiringTimeout covers a deploy that just restarted loopdatabases and the operator: the
	// first grant check, the first sweep a minute later and the scrape after it.
	wiringTimeout = 5 * time.Minute
	// failureWindow is how far back a failed call counts, and the wait outlasts it, so one
	// failure while the API itself was rolling out clears.
	failureWindow = 8 * time.Minute
)

var _ = Describe("Size cap wiring", Label("live", "dogfood", "size-cap-wiring"), Ordered, func() {
	var ctx context.Context
	var cancel context.CancelFunc

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), wiringTimeout+failureWindow+time.Minute)
	})
	AfterAll(func() { cancel() })

	It("keeps the read only reason settable by the provisioner on the tenant cluster", func() {
		Expect(WaitFor(ctx, "the PostgresParameterGrant of "+readOnlyReasonParameter+" is Ready", wiringTimeout, 10*time.Second, func(ctx context.Context) (bool, string) {
			out, err := HostKubectl(ctx, "--context", "core", "-n", tenantDatabasesNamespace, "get", "postgresparametergrants", "-o", "json")
			if err != nil {
				return false, err.Error()
			}
			var list struct {
				Items []struct {
					Metadata struct{ Name string } `json:"metadata"`
					Spec     struct{ Parameter, Role string }
					Status   struct {
						Conditions []struct{ Type, Status, Reason, Message string }
					}
				}
			}
			if err := json.Unmarshal([]byte(out), &list); err != nil {
				return false, err.Error()
			}
			for _, g := range list.Items {
				if g.Spec.Parameter != readOnlyReasonParameter || g.Spec.Role != provisionerRole {
					continue
				}
				for _, c := range g.Status.Conditions {
					if c.Type == "Ready" {
						return c.Status == "True", g.Metadata.Name + " is " + c.Reason + ": " + c.Message
					}
				}
				return false, g.Metadata.Name + " has no Ready condition yet"
			}
			return false, "no PostgresParameterGrant for " + readOnlyReasonParameter + " to " + provisionerRole
		})).To(Succeed())
	})

	It("runs the size sweep, scraped, and reaches the platform API", func() {
		store := os.Getenv(metricsStoreEnv)
		Expect(store).ToNot(BeEmpty(), "%s is not set", metricsStoreEnv)
		query := alertsignals.PrometheusQuery(&http.Client{Timeout: 30 * time.Second}, store)
		Expect(WaitFor(ctx, "loopdatabases sweeps without a failed call to the API", failureWindow, 20*time.Second, func(ctx context.Context) (bool, string) {
			sweeps, err := query(ctx, `loopdatabases_size_sweeps_total > 0`)
			if err != nil {
				return false, err.Error()
			}
			if sweeps == 0 {
				return false, "no loopdatabases_size_sweeps_total above 0 in the metrics store: the sweep is off or not scraped"
			}
			failed, err := query(ctx, `increase(loopdatabases_plan_limits_failures_total[5m]) > 0 or increase(loopdatabases_size_notice_failures_total[5m]) > 0`)
			if err != nil {
				return false, err.Error()
			}
			return failed == 0, "a plan limits call or a size notice failed in the last five minutes"
		})).To(Succeed())
	})
})
