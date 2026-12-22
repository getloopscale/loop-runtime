// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The source archive reconciler (sourcearchive.Reconciler), the backstop of the publish
// protocol: it drops unfinished publishes and removes objects nothing accounts for. A
// growing backlog or oldest age is a publish path that keeps failing; orphans removed in
// every run are writes landing after their database connection was lost.
var (
	// SourceReconcileDuration is how long one run took, by its outcome (ok or failed).
	SourceReconcileDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "loop_runtime_source_reconcile_duration_seconds",
		Help:    "Duration of one run of the source archive reconciler, by outcome.",
		Buckets: prometheus.ExponentialBuckets(0.1, 4, 8),
	}, []string{"outcome"})

	// SourceReconcileObjectsExamined counts the source objects a run looked at.
	SourceReconcileObjectsExamined = promauto.NewCounter(prometheus.CounterOpts{
		Name: "loop_runtime_source_reconcile_objects_examined_total",
		Help: "Source archive objects of the bucket the reconciler looked at.",
	})

	// SourceReconcileOrphansRemoved counts the objects a run removed because nothing accounted for them.
	SourceReconcileOrphansRemoved = promauto.NewCounter(prometheus.CounterOpts{
		Name: "loop_runtime_source_reconcile_orphans_removed_total",
		Help: "Source archive objects the reconciler removed because no reference, publish or queued removal accounted for them.",
	})

	// SourcePublicationsPending is how many publishes are unfinished, across tenants.
	SourcePublicationsPending = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "loop_runtime_source_publications_pending",
		Help: "Source archive publishes reserved and not finished, read by the reconciler at the start of each run.",
	})

	// SourcePublicationOldestAge is the age of the oldest unfinished publish.
	SourcePublicationOldestAge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "loop_runtime_source_publication_oldest_age_seconds",
		Help: "Seconds since the oldest unfinished source archive publish was reserved; 0 when none is.",
	})
)
