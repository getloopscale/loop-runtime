// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package billinghttp

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
	"github.com/getloopscale/loop-runtime/pkg/domain"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	errorshttp "github.com/getloopscale/loop-runtime/pkg/errors/http"
)

// AccountSuspendedCode is the code of the 402 a suspended Account gets. The CLI and the
// dashboard read it to say "pay" instead of "upgrade".
const AccountSuspendedCode = "ACCOUNT_SUSPENDED"

// RequireStanding returns the middleware that refuses a build, a deploy or a change to what
// runs while the tenant's Account is suspended for an unpaid renewal (#1388):
//
//   - nil source or no tenant on the request: pass through, as the plan gates
//   - suspended: 402 ACCOUNT_SUSPENDED, saying why, since when and where to pay
//   - standing unreadable: 503 PLATFORM_DEGRADED, never an allow
//
// An Account in its grace period passes: Stripe is still retrying the payment.
func RequireStanding(source standing.Source, tenantFrom func(r *http.Request) string, upgradeURL string, logger *slog.Logger) func(http.Handler) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if source == nil {
				next.ServeHTTP(w, r)
				return
			}
			tenantID := tenantFrom(r)
			if tenantID == "" {
				next.ServeHTTP(w, r)
				return
			}
			st, err := source.AccountStanding(r.Context(), tenantID)
			if err != nil {
				logger.Error("account standing unreadable; refusing the request", "tenant", tenantID, "error", err)
				errorshttp.WriteJSON(w, r, loopruntimeerrors.ErrPlatformDegraded.Wrap(
					"the account's billing standing could not be read; retry or contact support"))
				return
			}
			if !st.RefusesChanges() {
				next.ServeHTTP(w, r)
				return
			}
			if err := WriteAccountSuspended(w, st, upgradeURL); err != nil {
				logger.Error("write account suspended response", "tenant", tenantID, "error", err)
			}
		})
	}
}

// WriteAccountSuspended answers 402 ACCOUNT_SUSPENDED. Its field names are a stability
// contract with the CLI and the dashboard: add fields, never rename.
func WriteAccountSuspended(w http.ResponseWriter, st standing.Standing, upgradeURL string) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusPaymentRequired)
	return json.NewEncoder(w).Encode(map[string]any{
		"code":           AccountSuspendedCode,
		"message":        AccountSuspendedMessage(st, upgradeURL),
		"plan":           st.Plan,
		"state":          string(st.State),
		"grace_ended_at": st.GraceEndsAt.UTC().Format(time.RFC3339Nano),
		"upgrade_url":    upgradeURL,
	})
}

// AccountSuspendedMessage is the refusal a person reads: what is refused, why, since when,
// and where to pay. The commit status of a refused push carries it too.
func AccountSuspendedMessage(st standing.Standing, upgradeURL string) string {
	return fmt.Sprintf("This account is suspended: the renewal of its %s plan is unpaid and its grace period ended on %s. "+
		"Builds, deploys and changes to running apps are refused until the payment goes through. %s",
		domain.PlanTier(st.Plan).DisplayName(), st.GraceEndsAt.UTC().Format("2006-01-02"), paymentAdvice(upgradeURL))
}

// AccountSuspendedSummary is the refusal where the room is short, the commit status of a
// refused push (GitHub keeps 140 characters): what is refused and what to do. The status
// links to the billing page.
const AccountSuspendedSummary = "Account suspended: its plan renewal is unpaid. Update the payment method to build and deploy again."

// paymentAdvice names the billing address when a person can open it from anywhere, as
// policy.UpgradeAdvice does.
func paymentAdvice(upgradeURL string) string {
	if strings.HasPrefix(upgradeURL, "https://") || strings.HasPrefix(upgradeURL, "http://") {
		return "Update the payment method at " + upgradeURL + " to continue."
	}
	return "Update the payment method on the billing page to continue."
}
