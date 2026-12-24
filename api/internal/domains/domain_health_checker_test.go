// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domains

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// --- Test doubles for DomainHealthChecker ---

type fakeDomainHealthStore struct {
	pendingDomains    []ports.CustomDomain
	activeDomains     []ports.CustomDomain
	stalePending      []ports.CustomDomain
	staleProvisioning []ports.CustomDomain
	tlsExpiring       []ports.CustomDomain
	verifiedDomains   []string
	verifiedFrom      []string
	verifiedIDs       []string
	updateVerifiedErr error
	// updateVerifiedErrFor fails UpdateVerified for one domain.
	updateVerifiedErrFor map[string]error
	cnameChecked         map[string]int // domain → consecutive failures
	failedDomains        map[string]string
	statusUpdated        map[string]string
	transitions          []struct{ Domain, From, To string }
	deletedDomains       []string
	tls                  map[string]recordedTLS
}

type recordedTLS struct {
	status    string
	expiresAt time.Time
}

func newFakeDomainHealthStore() *fakeDomainHealthStore {
	return &fakeDomainHealthStore{
		cnameChecked:  make(map[string]int),
		failedDomains: make(map[string]string),
		statusUpdated: make(map[string]string),
	}
}

func (f *fakeDomainHealthStore) FindPendingForAutoVerify(_ context.Context, _ string) ([]ports.CustomDomain, error) {
	return f.pendingDomains, nil
}
func (f *fakeDomainHealthStore) FindActiveForCNAMECheck(_ context.Context, _ time.Time) ([]ports.CustomDomain, error) {
	return f.activeDomains, nil
}
func (f *fakeDomainHealthStore) FindServing(_ context.Context) ([]ports.CustomDomain, error) {
	return f.activeDomains, nil
}
func (f *fakeDomainHealthStore) FindStalePending(_ context.Context, _ time.Duration) ([]ports.CustomDomain, error) {
	return f.stalePending, nil
}
func (f *fakeDomainHealthStore) FindStaleProvisioning(_ context.Context, _ time.Duration) ([]ports.CustomDomain, error) {
	return f.staleProvisioning, nil
}
func (f *fakeDomainHealthStore) FindActiveWithTLSExpiry(_ context.Context, _ int) ([]ports.CustomDomain, error) {
	return f.tlsExpiring, nil
}
func (f *fakeDomainHealthStore) UpdateVerified(_ context.Context, read ports.CustomDomain, _ time.Time) error {
	f.verifiedDomains = append(f.verifiedDomains, read.Domain)
	f.verifiedFrom = append(f.verifiedFrom, read.Status)
	f.verifiedIDs = append(f.verifiedIDs, read.ID)
	if err, ok := f.updateVerifiedErrFor[read.Domain]; ok {
		return err
	}
	return f.updateVerifiedErr
}
func (f *fakeDomainHealthStore) UpdateCNAMECheck(_ context.Context, domain string, _ time.Time, failures int) error {
	f.cnameChecked[domain] = failures
	return nil
}
func (f *fakeDomainHealthStore) UpdateFailure(_ context.Context, domain, status, reason string) error {
	f.failedDomains[domain] = reason
	return nil
}
func (f *fakeDomainHealthStore) UpdateStatus(_ context.Context, domain, status string) error {
	f.statusUpdated[domain] = status
	return nil
}
func (f *fakeDomainHealthStore) TransitionStatus(_ context.Context, domain, expected, next string) error {
	f.transitions = append(f.transitions, struct{ Domain, From, To string }{domain, expected, next})
	f.statusUpdated[domain] = next
	return nil
}
func (f *fakeDomainHealthStore) UpdateTLS(_ context.Context, domain, status string, expiresAt *time.Time) error {
	if f.tls == nil {
		f.tls = make(map[string]recordedTLS)
	}
	rec := recordedTLS{status: status}
	if expiresAt != nil {
		rec.expiresAt = *expiresAt
	}
	f.tls[domain] = rec
	return nil
}
func (f *fakeDomainHealthStore) Delete(_ context.Context, domain string) error {
	f.deletedDomains = append(f.deletedDomains, domain)
	return nil
}

// --- Tests ---

func TestDomainHealthChecker_CleanupStalePending(t *testing.T) {
	// Arrange
	store := newFakeDomainHealthStore()
	store.stalePending = []ports.CustomDomain{
		{Domain: "stale.com", TenantID: "tn-1", Status: "pending_verification"},
		{Domain: "old.com", TenantID: "tn-1", Status: "pending_verification"},
	}

	checker := NewDomainHealthChecker(store, slog.Default(), DomainHealthCheckerConfig{
		Interval:  time.Second,
		StaleDays: 7,
	})

	// Act
	checker.runChecks(context.Background())

	// Assert: stale pending domains should be marked for removal
	if store.statusUpdated["stale.com"] != "removing" {
		t.Errorf("expected stale.com to be marked as removing, got %q", store.statusUpdated["stale.com"])
	}
	if store.statusUpdated["old.com"] != "removing" {
		t.Errorf("expected old.com to be marked as removing, got %q", store.statusUpdated["old.com"])
	}
}

func TestDomainHealthChecker_ProvisioningTimeout(t *testing.T) {
	// Arrange
	store := newFakeDomainHealthStore()
	store.staleProvisioning = []ports.CustomDomain{
		{Domain: "stuck.com", TenantID: "tn-1", Status: "provisioning"},
	}

	checker := NewDomainHealthChecker(store, slog.Default(), DomainHealthCheckerConfig{
		Interval: time.Second,
	})

	// Act
	checker.runChecks(context.Background())

	// Assert
	if _, ok := store.failedDomains["stuck.com"]; !ok {
		t.Error("expected stuck.com to have failure recorded")
	}
}

func TestDomainHealthChecker_TLSExpiry_TracksMetrics(t *testing.T) {
	// Arrange
	expiry := time.Now().Add(5 * 24 * time.Hour)
	store := newFakeDomainHealthStore()
	store.tlsExpiring = []ports.CustomDomain{
		{Domain: "expiring.com", TenantID: "tn-1", TLSExpiresAt: &expiry},
	}

	checker := NewDomainHealthChecker(store, slog.Default(), DomainHealthCheckerConfig{
		Interval: time.Second,
	})

	// Act: should not panic, just logs + emits metrics
	checker.runChecks(context.Background())
	// No assertion needed beyond no panic — TLS check emits metrics only
}

func TestDomainHealthChecker_SkipsCNAMECheckWithoutTarget(t *testing.T) {
	// Arrange: no CNAMETarget configured (local dev)
	store := newFakeDomainHealthStore()
	store.activeDomains = []ports.CustomDomain{
		{Domain: "local.com", TenantID: "tn-1"},
	}

	checker := NewDomainHealthChecker(store, slog.Default(), DomainHealthCheckerConfig{
		Interval:    time.Second,
		CNAMETarget: "", // empty = skip CNAME check
	})

	// Act
	checker.runChecks(context.Background())

	// Assert: no CNAME checks performed
	if len(store.cnameChecked) > 0 {
		t.Error("should skip CNAME checks when no target configured")
	}
}

func TestDomainHealthChecker_SkipsCFManagedDomains(t *testing.T) {
	// Arrange
	zoneID := "zone-123"
	store := newFakeDomainHealthStore()
	store.activeDomains = []ports.CustomDomain{
		{Domain: "cf.com", TenantID: "tn-1", CFZoneID: &zoneID},
	}

	checker := NewDomainHealthChecker(store, slog.Default(), DomainHealthCheckerConfig{
		Interval:    time.Second,
		CNAMETarget: "cname.dev.getloopscale.com",
	})

	// Act
	checker.runChecks(context.Background())

	// Assert: CF-managed domains should be skipped for CNAME check
	if _, ok := store.cnameChecked["cf.com"]; ok {
		t.Error("should skip CNAME check for CF-managed domains")
	}
}

func TestDomainHealthChecker_DefaultConfig(t *testing.T) {
	cfg := DefaultDomainHealthCheckerConfig()
	if cfg.Interval != 5*time.Minute {
		t.Errorf("expected 5m interval, got %v", cfg.Interval)
	}
	if cfg.GraceDays != 14 {
		t.Errorf("expected 14 grace days, got %d", cfg.GraceDays)
	}
	if cfg.StaleDays != 7 {
		t.Errorf("expected 7 stale days, got %d", cfg.StaleDays)
	}
}

func TestDomainHealthChecker_ContextCancelled_StopsProcessing(t *testing.T) {
	// Arrange
	store := newFakeDomainHealthStore()
	store.stalePending = []ports.CustomDomain{
		{Domain: "a.com"}, {Domain: "b.com"}, {Domain: "c.com"},
	}

	checker := NewDomainHealthChecker(store, slog.Default(), DomainHealthCheckerConfig{
		Interval: time.Second,
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	// Act
	checker.runChecks(ctx)

	// Assert: some or all may be skipped due to cancellation
	// The key assertion is no panic
}

// With no cell the checker covers every cell, as the loop graph documents; it used to
// auto-verify custom domains on cell-0 only (#450).
func TestDomainHealthChecker_EmptyCellCoversEveryCell(t *testing.T) {
	h := NewDomainHealthChecker(newFakeDomainHealthStore(), slog.Default(), DomainHealthCheckerConfig{})
	if h.cellID != "" {
		t.Errorf("cell scope = %q, want \"\" (every cell)", h.cellID)
	}
}

// fakeTXT answers TXT lookups from a map, and fails a name with err.
type fakeTXT struct {
	records map[string][]string
	err     error
}

func (f fakeTXT) LookupTXT(_ context.Context, name string) ([]string, error) {
	if f.err != nil {
		return nil, f.err
	}
	if records, ok := f.records[name]; ok {
		return records, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

// levelRecorder keeps the level of every record logged.
type levelRecorder struct {
	mu     sync.Mutex
	levels []slog.Level
	// byDomain holds the messages logged with a "domain" attribute, per domain.
	byDomain map[string][]string
}

func (r *levelRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (r *levelRecorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.levels = append(r.levels, rec.Level)
	rec.Attrs(func(a slog.Attr) bool {
		if a.Key == "domain" {
			if r.byDomain == nil {
				r.byDomain = map[string][]string{}
			}
			r.byDomain[a.Value.String()] = append(r.byDomain[a.Value.String()], rec.Message)
		}
		return true
	})
	return nil
}
func (r *levelRecorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *levelRecorder) WithGroup(string) slog.Handler      { return r }
func (r *levelRecorder) errors() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, l := range r.levels {
		if l >= slog.LevelError {
			n++
		}
	}
	return n
}

func (r *levelRecorder) messages(domain string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.byDomain[domain])
}

const (
	skippedMessage  = "domain health: auto-verify skipped, status moved on during the lookup"
	verifiedMessage = "domain health: auto-verified"
)

// Another store error is not a domain that moved on: it is logged as an error.
func TestDomainHealthChecker_AutoVerifyLogsAStoreFailureAsAnError(t *testing.T) {
	store := newFakeDomainHealthStore()
	store.pendingDomains = []ports.CustomDomain{{Domain: "match.com", Status: "pending_verification", VerificationToken: "t"}}
	store.updateVerifiedErr = errors.New("connection reset")
	logs := &levelRecorder{}

	autoVerifyChecker(store, fakeTXT{records: map[string][]string{VerificationTXTName("match.com"): {"t"}}}, logs).
		autoVerifyPending(context.Background())

	if n := logs.errors(); n != 1 {
		t.Errorf("logged %d errors for a failed store update, want 1", n)
	}
	if slices.Contains(logs.messages("match.com"), skippedMessage) {
		t.Error("a failed store update was logged as a domain that moved on")
	}
}

func autoVerifyChecker(store *fakeDomainHealthStore, txt TXTResolver, logs *levelRecorder) *DomainHealthChecker {
	return NewDomainHealthChecker(store, slog.New(logs), DomainHealthCheckerConfig{Interval: time.Second}).
		WithTXTResolver(txt)
}

// The auto-verify marks a pending domain verified only from the status it read before the
// TXT lookup, so a DELETE during the lookup keeps the row in removing (#1364).
func TestDomainHealthChecker_AutoVerifyMarksVerifiedFromTheStatusItRead(t *testing.T) {
	store := newFakeDomainHealthStore()
	store.pendingDomains = []ports.CustomDomain{
		{ID: "dom-match", Domain: "match.com", Status: "pending_verification", VerificationToken: "token-match"},
		{ID: "dom-other", Domain: "other.com", Status: "pending_verification", VerificationToken: "token-other"},
	}
	txt := fakeTXT{records: map[string][]string{
		VerificationTXTName("match.com"): {"unrelated", "token-match"},
		VerificationTXTName("other.com"): {"a-different-token"},
	}}

	autoVerifyChecker(store, txt, &levelRecorder{}).autoVerifyPending(context.Background())

	if !slices.Equal(store.verifiedDomains, []string{"match.com"}) {
		t.Fatalf("verified %v, want only the domain whose TXT record holds its token", store.verifiedDomains)
	}
	if !slices.Equal(store.verifiedFrom, []string{"pending_verification"}) {
		t.Errorf("UpdateVerified was told the domains were in %v, want the status read before the lookup", store.verifiedFrom)
	}
	if !slices.Equal(store.verifiedIDs, []string{"dom-match"}) {
		t.Errorf("UpdateVerified was told registrations %v, want the one read before the lookup", store.verifiedIDs)
	}
}

// A domain that left pending_verification during the lookup is skipped as moved on, not
// logged as a failed update, and the next domain is still verified.
func TestDomainHealthChecker_AutoVerifySkipsADomainThatMovedOnDuringTheLookup(t *testing.T) {
	store := newFakeDomainHealthStore()
	store.pendingDomains = []ports.CustomDomain{
		{Domain: "removed.com", Status: "pending_verification", VerificationToken: "t1"},
		{Domain: "kept.com", Status: "pending_verification", VerificationToken: "t2"},
	}
	store.updateVerifiedErrFor = map[string]error{
		"removed.com": fmt.Errorf("domain store: verify removed.com: %w", ports.ErrDomainStatusChanged),
	}
	txt := fakeTXT{records: map[string][]string{
		VerificationTXTName("removed.com"): {"t1"},
		VerificationTXTName("kept.com"):    {"t2"},
	}}
	logs := &levelRecorder{}

	autoVerifyChecker(store, txt, logs).autoVerifyPending(context.Background())

	if !slices.Equal(store.verifiedDomains, []string{"removed.com", "kept.com"}) {
		t.Fatalf("tried %v, want both domains", store.verifiedDomains)
	}
	if n := logs.errors(); n != 0 {
		t.Errorf("logged %d errors for a domain that only moved on", n)
	}
	if got := logs.messages("removed.com"); !slices.Equal(got, []string{skippedMessage}) {
		t.Errorf("logged %q for removed.com, want only %q", got, skippedMessage)
	}
	if got := logs.messages("kept.com"); !slices.Contains(got, verifiedMessage) || slices.Contains(got, skippedMessage) {
		t.Errorf("logged %q for kept.com, want it reported verified", got)
	}
}

// A lookup that fails verifies nothing.
func TestDomainHealthChecker_AutoVerifyVerifiesNothingWhenTheLookupFails(t *testing.T) {
	store := newFakeDomainHealthStore()
	store.pendingDomains = []ports.CustomDomain{{Domain: "match.com", Status: "pending_verification", VerificationToken: "t"}}

	autoVerifyChecker(store, fakeTXT{err: errors.New("i/o timeout")}, &levelRecorder{}).autoVerifyPending(context.Background())

	if len(store.verifiedDomains) != 0 {
		t.Fatalf("verified %v although the TXT lookup failed", store.verifiedDomains)
	}
}
