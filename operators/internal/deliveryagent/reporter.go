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
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// StatusGateway is what the reporter asks of the API's cell gateway; *cellapi.Client is
// one.
type StatusGateway interface {
	StatusVersions(ctx context.Context, environmentUIDs []string) ([]int64, error)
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
	// observation must be read after its status version was handed out.
	Reader client.Reader
	// ReadTimeout bounds each read from the API server, so a read that never answers
	// costs one environment one report, not every report after it while the lease is
	// still renewed. It only schedules: the outbox's version decides what is taken.
	ReadTimeout time.Duration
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
	case c.Gateway == nil || c.Reader == nil:
		return errors.New("status reporter: no gateway or reader")
	case c.ReadTimeout <= 0:
		return fmt.Errorf("status reporter: read timeout %s is not positive", c.ReadTimeout)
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
// The reporter keeps nothing between reports: each report gets the versions again and
// sends every observation again, changed or not (CheckResend). An unchanged observation
// is answered unchanged and moves nothing in the outbox.
type Reporter struct {
	cfg ReporterConfig
}

// NewReporter checks the configuration and returns the reporter.
func NewReporter(cfg ReporterConfig) (*Reporter, error) {
	if cfg.Sleep == nil {
		cfg.Sleep = sleep
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &Reporter{cfg: cfg}, nil
}

// NeedLeaderElection is true, and the model rests on it: only the elected agent runs
// every step to the send (H2 in StatusVersion). An agent that lost its lease may still
// finish a step it began, which the model's "old" emitter does; the outbox refuses what
// it sends once any later change moved the version.
func (r *Reporter) NeedLeaderElection() bool { return true }

// Start reports until ctx ends.
func (r *Reporter) Start(ctx context.Context) error {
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

// registered is an environment of the cell and its App namespace.
type registered struct {
	uid       string
	namespace string
}

// Report reports every registered environment once. It returns how many observations
// the outbox took as a change, and an error when the report could not run: the
// registrations or the versions could not be read, or the gateway stopped serving the
// cell. A failure of one environment's read or report is logged and leaves the others.
func (r *Reporter) Report(ctx context.Context) (int, error) {
	envs, err := r.registered(ctx)
	if err != nil {
		return 0, err
	}
	changed := 0
	for start := 0; start < len(envs); start += cellapi.MaxVersionsBatch {
		chunk := envs[start:min(start+cellapi.MaxVersionsBatch, len(envs))]
		uids := make([]string, len(chunk))
		for i, e := range chunk {
			uids[i] = e.uid
		}
		// GetVersion: every observation below is read after this answer.
		versions, err := r.cfg.Gateway.StatusVersions(ctx, uids)
		if err != nil {
			return changed, notServed(fmt.Errorf("status versions: %w", err))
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

// registered lists the environments registered for the cell with one App namespace,
// sorted by UID. An environment with more than one registration is left out, as the
// agent leaves out its commands.
func (r *Reporter) registered(ctx context.Context) ([]registered, error) {
	var regs loopruntimev1.EnvironmentRegistrationList
	listCtx, cancel := context.WithTimeout(ctx, r.cfg.ReadTimeout)
	defer cancel()
	if err := r.cfg.Reader.List(listCtx, &regs, client.InNamespace(r.cfg.PlatformNamespace)); err != nil {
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
		if len(app) == 1 {
			envs = append(envs, registered{uid: uid, namespace: app[0]})
		}
	}
	kept := envs[:0]
	for _, e := range envs {
		if count[e.uid] == 1 {
			kept = append(kept, e)
		}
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
		return false, nil
	case rel == nil:
		return false, nil
	case rel.Spec.Identity.EnvironmentUID != e.uid:
		// The namespace holds another environment's release: not this one's to report.
		log.Info("the release names another environment", "release_environment", rel.Spec.Identity.EnvironmentUID)
		return false, nil
	}
	took, err := r.cfg.Gateway.ReportStatus(ctx, observe(e.uid, version, rel))
	switch code := cellapi.CodeOf(err); {
	case err == nil:
		return took, nil
	case code == cellapi.CodeUnauthenticated || code == cellapi.CodeForbidden:
		return false, notServed(fmt.Errorf("report status: %w", err))
	case code == cellapi.CodeStatusStale:
		// The version moved after it was handed out: the next report reads again.
		log.V(1).Info("the status is stale", "detail", err.Error())
	case code != "":
		log.Error(err, "the outbox refused the status", "code", code)
	default:
		log.Error(err, "the status report's outcome is unknown")
	}
	return false, nil
}

// read returns the release in ns, or nil when there is none.
func (r *Reporter) read(ctx context.Context, ns string) (*loopruntimev1.EnvironmentRelease, error) {
	ctx, cancel := context.WithTimeout(ctx, r.cfg.ReadTimeout)
	defer cancel()
	return readRelease(ctx, r.cfg.Reader, ns)
}

// observe is StatusVersion's Observe: the release as read, at the version got before the
// read. ObservedGeneration and Ready come from the Ready condition, so a condition left
// from an earlier generation reports that generation, not this one.
func observe(environmentUID string, version int64, rel *loopruntimev1.EnvironmentRelease) cellapi.Status {
	s := cellapi.Status{
		EnvironmentUID: environmentUID,
		Version:        version,
		ResourceUID:    string(rel.UID),
		PlacementEpoch: rel.Spec.Epoch,
		Revision:       rel.Spec.Revision,
		Generation:     rel.Generation,
		SnapshotDigest: digestOf(rel.Spec.Snapshot),
	}
	if c := apimeta.FindStatusCondition(rel.Status.Conditions, loopruntimev1.TypeReady); c != nil {
		s.ObservedGeneration = c.ObservedGeneration
		s.Ready = c.Status == metav1.ConditionTrue
	}
	return s
}
