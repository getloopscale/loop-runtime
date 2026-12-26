// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// StatusGateway is what the reporter asks of the API's cell gateway; *cellapi.Client is
// one.
type StatusGateway interface {
	Observe(ctx context.Context, o cellapi.Observation) (string, error)
	StatusVersions(ctx context.Context, environmentUIDs []string, candidates []cellapi.CandidateRef) ([]int64, []cellapi.CandidateOutcome, error)
	ReportStatus(ctx context.Context, s cellapi.Status) (changed bool, err error)
}

// ReporterConfig is what the reporter needs.
type ReporterConfig struct {
	// CellID is the cell the reporter runs in; it reports only environments registered
	// for it.
	CellID string
	// PlatformNamespace holds the cell's EnvironmentRegistrations.
	PlatformNamespace string
	Gateway           StatusGateway
	// Reader reads straight from the API server, never from an informer cache: an
	// observation must be read after its status version was handed out. Each of its
	// requests must be bounded, discovery included, so a request that never answers
	// costs one environment one report, not every report after it while the lease is
	// still renewed; the cell operator builds it so (statusReader).
	Reader client.Reader
	// StatusWriter records on a release the outcome of its revision
	// (status.candidateOutcome), the one status field the agent writes.
	StatusWriter client.SubResourceWriter
	// Interval is the pause between two reports of every environment.
	Interval time.Duration
	// MaxBackoff bounds the pause after a report that could not run.
	MaxBackoff time.Duration
	// Sleep waits d or until ctx ends; nil waits on a timer.
	Sleep func(ctx context.Context, d time.Duration) error
	Log   logr.Logger
}

func (c ReporterConfig) validate() error {
	switch {
	case c.CellID == "" || c.PlatformNamespace == "":
		return errors.New("status reporter: no cell ID or platform namespace")
	case c.Gateway == nil || c.Reader == nil || c.StatusWriter == nil:
		return errors.New("status reporter: no gateway, reader or status writer")
	case c.Interval <= 0 || c.MaxBackoff < c.Interval:
		return fmt.Errorf("status reporter: interval %s and max backoff %s", c.Interval, c.MaxBackoff)
	}
	return nil
}

// Reporter reports the status of each release in the cell at the status version the
// outbox holds for its environment (StatusVersion's emitter in formal/delivery): it gets
// the version, reads the release after that, and sends the observation with the version.
// The outbox takes it only while that version is still current, so an observation read
// before any later change is refused, and the next report reads again.
//
// Before it gets the versions, the reporter reads each release once more to name the
// revision it holds, and the gateway answers with each version how that revision's
// operation stands: a terminal outcome goes on the release (outcome.go), where the operator
// confirms or gives up its candidate. That read only names what to ask about; the
// observation sent is the read after the version.
//
// The reporter keeps nothing between reports but its observation session: each report
// gets the versions again and sends every observation again, changed or not
// (CheckResend). An unchanged observation is answered unchanged and moves nothing in the
// outbox.
//
// Each report is one report of the reporter's observation session (CellDeadlines'
// Connect and Send): it opens with Observe, and every status it sends names the session
// and the report. The session is new for every reporter and every Start, which is one
// leadership term; the reports of a session count from 1. An environment of the cell the
// reporter cannot observe is reported so, with the reason, never left out in silence: the
// API decides nothing about it until a later report of the session carries it.
type Reporter struct {
	cfg ReporterConfig
	// session and seq are the observation session and its latest report. Only the
	// goroutine that runs Start, or the caller of Report, touches them.
	session string
	seq     int64
}

// NewReporter checks the configuration and returns the reporter.
func NewReporter(cfg ReporterConfig) (*Reporter, error) {
	if cfg.Sleep == nil {
		cfg.Sleep = sleep
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &Reporter{cfg: cfg, session: uuid.NewString()}, nil
}

// NeedLeaderElection is true, and the model rests on it: only the elected agent runs
// every step to the send (H2 in StatusVersion). An agent that lost its lease may still
// finish a step it began, which the model's "old" emitter does; the outbox refuses what
// it sends once any later change moved the version.
func (r *Reporter) NeedLeaderElection() bool { return true }

// Start reports until ctx ends, in an observation session of its own.
func (r *Reporter) Start(ctx context.Context) error {
	r.session, r.seq = uuid.NewString(), 0
	backoff := r.cfg.Interval
	for {
		_, err := r.Report(ctx)
		wait := r.cfg.Interval
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			r.cfg.Log.Error(err, "status report failed", "retry_in", backoff)
			wait, backoff = backoff, min(2*backoff, r.cfg.MaxBackoff)
		default:
			backoff = r.cfg.Interval
		}
		if err := r.cfg.Sleep(ctx, wait); err != nil {
			return nil
		}
	}
}

// registered is an environment of the cell and its App namespace, or the reason its
// registrations name no single release to observe.
type registered struct {
	uid         string
	namespace   string
	unavailable string
}

// ErrSessionReplaced is a report refused because a later observation session of the
// cell replaced the reporter's: another agent holds the lease, or held it and its late
// report arrived. The reporter's next report opens a new session.
var ErrSessionReplaced = errors.New("status reporter: a later observation session of the cell replaced this one")

// Report reports every registered environment once, in the next report of the session.
// It returns how many observations the outbox took as a change, and an error when the
// report could not run: the registrations or the versions could not be read, the report
// could not be opened, or the gateway stopped serving the cell. A failure of one
// environment's read or report is reported as such and leaves the others.
func (r *Reporter) Report(ctx context.Context) (int, error) {
	envs, err := r.registered(ctx)
	if err != nil {
		return 0, err
	}
	r.seq++
	// Connect, and the instant the report is taken: every status below belongs to it.
	outcome, err := r.cfg.Gateway.Observe(ctx, cellapi.Observation{SessionID: r.session, ReportSeq: r.seq})
	switch {
	case err != nil:
		return 0, notServed(fmt.Errorf("open report %d of the observation session: %w", r.seq, err))
	case outcome == cellapi.OutcomeStale:
		// A late first report of a deposed agent may have replaced this session after it
		// opened: the next report opens a new one, which no late report names.
		r.session, r.seq = uuid.NewString(), 0
		return 0, ErrSessionReplaced
	}
	changed := 0
	var observable []registered
	for _, e := range envs {
		if e.unavailable == "" {
			observable = append(observable, e)
			continue
		}
		if err := r.reportUnavailable(ctx, e.uid, e.unavailable); err != nil {
			return changed, err
		}
	}
	for start := 0; start < len(observable); start += cellapi.MaxVersionsBatch {
		chunk := observable[start:min(start+cellapi.MaxVersionsBatch, len(observable))]
		uids := make([]string, len(chunk))
		candidates := make([]cellapi.CandidateRef, len(chunk))
		held := make([]*loopruntimev1.EnvironmentRelease, len(chunk))
		for i, e := range chunk {
			uids[i] = e.uid
			// The revision whose outcome the report asks for is the one the release names
			// now; a release that cannot be read, or is another environment's, names none.
			if rel, err := r.read(ctx, e.namespace); err == nil && rel != nil && rel.Spec.Identity.EnvironmentUID == e.uid {
				held[i], candidates[i] = rel, candidateOf(rel)
			}
		}
		// GetVersion: every observation below is read after this answer.
		versions, outcomes, err := r.cfg.Gateway.StatusVersions(ctx, uids, candidates)
		if err != nil {
			return changed, notServed(fmt.Errorf("status versions: %w", err))
		}
		for i := range chunk {
			r.record(ctx, held[i], outcomes[i])
		}
		for i, e := range chunk {
			took, err := r.reportOne(ctx, e, versions[i])
			if err != nil {
				return changed, err
			}
			if took {
				changed++
			}
		}
	}
	return changed, nil
}

// record puts on the release the terminal outcome of its revision (Requery), once the
// operator admitted that revision and the release does not hold it yet. A failure is logged and left to the next
// report, which asks again.
func (r *Reporter) record(ctx context.Context, rel *loopruntimev1.EnvironmentRelease, got cellapi.CandidateOutcome) {
	value, terminal := terminalOutcome(got.Outcome)
	if rel == nil || !terminal || recorded(rel) || !admitted(rel) {
		return
	}
	if err := recordOutcome(ctx, r.cfg.StatusWriter, rel, value); err != nil {
		r.cfg.Log.Error(err, "record the outcome of the release's revision", "environment", rel.Spec.Identity.EnvironmentUID)
	}
}

// registered lists the environments registered for the cell, sorted by UID. One with
// more than one registration, whose commands the agent leaves out, or whose registration
// does not name exactly one App namespace, is listed with the reason it cannot be
// observed.
func (r *Reporter) registered(ctx context.Context) ([]registered, error) {
	var regs loopruntimev1.EnvironmentRegistrationList
	if err := r.cfg.Reader.List(ctx, &regs, client.InNamespace(r.cfg.PlatformNamespace)); err != nil {
		return nil, fmt.Errorf("list the cell's registrations: %w", err)
	}
	count := map[string]int{}
	var envs []registered
	for _, reg := range regs.Items {
		if reg.Spec.CellID != r.cfg.CellID {
			continue
		}
		uid := reg.Spec.Identity.EnvironmentUID
		count[uid]++
		var app []string
		for _, ns := range reg.Spec.Namespaces {
			if ns.Role == loopruntimev1.NamespaceRoleApp {
				app = append(app, ns.Name)
			}
		}
		e := registered{uid: uid}
		if len(app) == 1 {
			e.namespace = app[0]
		} else {
			e.unavailable = cellapi.UnavailableAppNamespaceAmbiguous
		}
		envs = append(envs, e)
	}
	kept := envs[:0]
	listed := map[string]bool{}
	for _, e := range envs {
		switch {
		case listed[e.uid]:
			continue
		case count[e.uid] > 1:
			e = registered{uid: e.uid, unavailable: cellapi.UnavailableDuplicateRegistration}
		}
		listed[e.uid] = true
		kept = append(kept, e)
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].uid < kept[j].uid })
	return kept, nil
}

// reportOne is Read and Send for one environment. It returns an error only when the
// gateway stopped serving the cell.
func (r *Reporter) reportOne(ctx context.Context, e registered, version int64) (bool, error) {
	log := r.cfg.Log.WithValues("environment", e.uid, "namespace", e.namespace, "version", version)
	if version == 0 {
		// The outbox holds no acknowledged apply of the environment: it refuses any
		// status until one is acknowledged, and that moves the version.
		return false, nil
	}
	rel, err := r.read(ctx, e.namespace)
	switch {
	case err != nil:
		log.Error(err, "read the release to report its status")
		return false, r.reportUnavailable(ctx, e.uid, cellapi.UnavailableReadFailed)
	case rel == nil:
		return false, r.reportUnavailable(ctx, e.uid, cellapi.UnavailableReleaseMissing)
	case rel.Spec.Identity.EnvironmentUID != e.uid:
		// The namespace holds another environment's release: not this one's to report.
		log.Info("the release names another environment", "release_environment", rel.Spec.Identity.EnvironmentUID)
		return false, r.reportUnavailable(ctx, e.uid, cellapi.UnavailableReleaseMissing)
	}
	held, err := releaseDigest(rel)
	if err != nil {
		log.Error(err, "the release's snapshot does not decode")
		return false, r.reportUnavailable(ctx, e.uid, cellapi.UnavailableReadFailed)
	}
	s := observe(e.uid, version, rel, held)
	s.SessionID, s.ReportSeq = r.session, r.seq
	took, err := r.cfg.Gateway.ReportStatus(ctx, s)
	return took, r.answered(log, err)
}

// reportUnavailable says the reporter could not observe the environment in this report,
// and why. It returns an error only when the gateway stopped serving the cell.
func (r *Reporter) reportUnavailable(ctx context.Context, uid, reason string) error {
	log := r.cfg.Log.WithValues("environment", uid, "unavailable", reason)
	_, err := r.cfg.Gateway.ReportStatus(ctx, cellapi.Status{
		EnvironmentUID: uid, SessionID: r.session, ReportSeq: r.seq, UnavailableReason: reason,
	})
	return r.answered(log, err)
}

// answered acts on the gateway's answer to one status. It returns an error only when the
// gateway stopped serving the cell.
func (r *Reporter) answered(log logr.Logger, err error) error {
	switch code := cellapi.CodeOf(err); {
	case err == nil:
		return nil
	case code == cellapi.CodeUnauthenticated || code == cellapi.CodeForbidden:
		return notServed(fmt.Errorf("report status: %w", err))
	case code == cellapi.CodeStatusStale:
		// The version moved after it was handed out, or the outbox holds no
		// acknowledgement of the environment in the cell: the next report reads again.
		log.V(1).Info("the status is stale", "detail", err.Error())
	case code != "":
		log.Error(err, "the outbox refused the status", "code", code)
	default:
		log.Error(err, "the status report's outcome is unknown")
	}
	return nil
}

// read returns the release in ns, or nil when there is none.
func (r *Reporter) read(ctx context.Context, ns string) (*loopruntimev1.EnvironmentRelease, error) {
	return readRelease(ctx, r.cfg.Reader, ns)
}

// observe is StatusVersion's Observe: the release as read, at the version got before the
// read. ObservedGeneration and Ready come from the Ready condition, so a condition left
// from an earlier generation reports that generation, not this one.
func observe(environmentUID string, version int64, rel *loopruntimev1.EnvironmentRelease, digest string) cellapi.Status {
	s := cellapi.Status{
		EnvironmentUID: environmentUID,
		Version:        version,
		ResourceUID:    string(rel.UID),
		PlacementEpoch: rel.Spec.Epoch,
		Revision:       rel.Spec.Revision,
		Generation:     rel.Generation,
		SnapshotDigest: digest,
		Components:     make([]cellapi.Component, 0, len(rel.Status.Components)),
	}
	for _, c := range rel.Status.Components {
		s.Components = append(s.Components, cellapi.Component{
			Name: c.Name, Role: c.Role, Epoch: c.Epoch, Revision: c.Revision, Generation: c.Generation,
			State: string(c.State), Reason: c.Reason,
		})
	}
	if c := apimeta.FindStatusCondition(rel.Status.Conditions, loopruntimev1.TypeReady); c != nil {
		s.ObservedGeneration = c.ObservedGeneration
		s.Ready = c.Status == metav1.ConditionTrue
	}
	return s
}
