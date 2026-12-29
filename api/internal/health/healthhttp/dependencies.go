// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package healthhttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	errorshttp "github.com/getloopscale/loop-runtime/pkg/errors/http"
)

// Dependency states a check reports.
const (
	stateConnected   = "connected"
	stateAuthFailed  = "auth_failed"
	stateUnreachable = "unreachable"
)

// StateNotRequired is what the deep health reports for a dependency nothing needs right now.
const StateNotRequired = "not_required"

// requiredWhile is a dependency that counts only while required says so.
type requiredWhile struct {
	ServiceHealthChecker
	required func() bool
}

// RequiredWhile makes c count, in the deep health and on the deploy routes, only while
// required returns true. It is asked on every check, so the answer may change at run time:
// Argo CD and Gitea count while a connected cell has spec.scope.argocd (#1921).
func RequiredWhile(required func() bool, c ServiceHealthChecker) ServiceHealthChecker {
	return &requiredWhile{ServiceHealthChecker: c, required: required}
}

// isRequired reports whether a dependency counts now; one not made by RequiredWhile always does.
func isRequired(c ServiceHealthChecker) bool {
	r, ok := c.(*requiredWhile)
	return !ok || r.required()
}

const dependencyCheckInterval = 30 * time.Second

// DependencyDownAfter is how many checks in a row must fail before a dependency is down. One
// slow answer is not an outage: on staging a Gitea token lookup took 6.75s under load, one
// check ran out of time and that single sample refused every deploy on the replica for a
// whole interval (#1260). With three, a dependency is down after three checks in a row
// failed (between 60 and about 100 seconds of outage at the 30 second interval and 5 second
// timeout), and back up on the first check that answers.
const DependencyDownAfter = 3

// DependencyMonitor checks the dependencies of the deploy path (Argo CD, Gitea) on every
// replica, every 30 seconds, and keeps what it saw (#1016). They are not part of readiness:
// the pod serves everything else without them. The deploy routes read the monitor to refuse
// at once while one is down, the deep health check shows it, and
// loop_runtime_deploy_dependency_up publishes it.
type DependencyMonitor struct {
	services []ServiceHealthChecker
	mu       sync.RWMutex
	states   map[string]string
	// failures counts the checks in a row that failed, per dependency.
	failures map[string]int
}

// NewDependencyMonitor returns a monitor of services; it knows nothing until RunOnce.
func NewDependencyMonitor(services ...ServiceHealthChecker) *DependencyMonitor {
	return &DependencyMonitor{services: services, states: map[string]string{}, failures: map[string]int{}}
}

// Start checks every 30 seconds until ctx is done.
func (m *DependencyMonitor) Start(ctx context.Context) {
	ticker := time.NewTicker(dependencyCheckInterval)
	defer ticker.Stop()
	for {
		m.RunOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// RunOnce checks every dependency once. A dependency goes down only after
// DependencyDownAfter failed checks in a row and comes back up on the first check that
// answers; until it has failed that often it keeps the state it had.
func (m *DependencyMonitor) RunOnce(ctx context.Context) {
	for _, svc := range m.services {
		if !isRequired(svc) {
			m.forget(svc.Name())
			continue
		}
		checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := svc.Check(checkCtx)
		cancel()
		m.record(ctx, svc.Name(), err)
	}
}

// forget drops what the monitor knows of a dependency nothing needs now: the deploy routes
// stop reading it, and once needed again it counts its failures from zero.
func (m *DependencyMonitor) forget(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, known := m.states[name]; known {
		metrics.DeployDependencyUp.DeleteLabelValues(name)
	}
	delete(m.states, name)
	delete(m.failures, name)
}

func (m *DependencyMonitor) record(ctx context.Context, name string, err error) {
	observed := checkState(err)
	m.mu.Lock()
	previous, known := m.states[name]
	if observed == stateConnected {
		m.failures[name] = 0
	} else {
		m.failures[name]++
	}
	failures := m.failures[name]
	state := previous
	if observed == stateConnected || failures >= DependencyDownAfter {
		state = observed
	}
	if state != "" {
		m.states[name] = state
		// Under the lock, so the gauge never shows another decision than the deploy
		// routes read.
		up := 0.0
		if state == stateConnected {
			up = 1
		}
		metrics.DeployDependencyUp.WithLabelValues(name).Set(up)
	}
	m.mu.Unlock()

	if err != nil {
		slog.WarnContext(ctx, "deploy dependency check failed",
			"dependency", name, "observed", observed, "consecutive_failures", failures,
			"down_after", DependencyDownAfter, "cause", safeCause(err))
	}
	if state != previous && (known || state != stateConnected) {
		slog.WarnContext(ctx, "deploy dependency state changed",
			"dependency", name, "from", previous, "to", state)
	}
}

// safeCause is the error of a check without the URL it requested: a *url.Error prints its
// URL, and a credential in a query string would reach the log with it.
func safeCause(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Op + ": " + urlErr.Err.Error()
	}
	return err.Error()
}

// States returns the last state of each dependency checked.
func (m *DependencyMonitor) States() map[string]string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]string, len(m.states))
	for name, state := range m.states {
		out[name] = state
	}
	return out
}

// down returns the first dependency, by name, whose last check failed.
func (m *DependencyMonitor) down() (name, state string, ok bool) {
	states := m.States()
	names := make([]string, 0, len(states))
	for n := range states {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if states[n] != stateConnected {
			return n, states[n], true
		}
	}
	return "", "", false
}

func checkState(err error) string {
	switch {
	case err == nil:
		return stateConnected
	case errors.Is(err, ErrServiceAuthFailed):
		return stateAuthFailed
	default:
		return stateUnreachable
	}
}

// RequireDeployDependencies refuses a request on the deploy path with 503
// DEPLOY_DEPENDENCY_UNAVAILABLE while the monitor reports one of its dependencies down,
// before the request starts work it could not finish. A dependency not checked yet does not
// refuse. A nil monitor refuses nothing.
func RequireDeployDependencies(m *DependencyMonitor) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if m == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if name, state, down := m.down(); down {
				errorshttp.WriteJSON(w, r, loopruntimeerrors.NewDeployDependencyUnavailable(name, state))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
