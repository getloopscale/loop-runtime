// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// namespaceReadCount counts the cleanup admission's reads of a namespace from the API server.
var namespaceReadCount atomic.Int64

// namespaceReadTimes holds how long each counted read took.
var (
	namespaceReadMu    sync.Mutex
	namespaceReadTimes []time.Duration
)

// namespaceReads is the cleanup admission's reader of namespaces in the harness: the API
// server, counted.
type namespaceReads struct{ client.Reader }

func (r namespaceReads) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	namespaceReadCount.Add(1)
	t0 := time.Now()
	err := r.Reader.Get(ctx, key, obj, opts...)
	namespaceReadMu.Lock()
	namespaceReadTimes = append(namespaceReadTimes, time.Since(t0))
	namespaceReadMu.Unlock()
	return err
}

// burstRound names the pods of each burst apart: the benchmark runs more than once.
var burstRound atomic.Int64

const burstNamespaces, burstPods, burstWorkers = 10, 500, 50

// burstBaseline are the namespaces on the exempt list in which BenchmarkCleanupCreateBurst
// measures CREATEs that the cleanup admission is not sent.
func burstBaseline() []string {
	out := make([]string, burstNamespaces)
	for i := range out {
		out[i] = fmt.Sprintf("%sburst-baseline-%d", fixturePrefix(), i)
	}
	return out
}

// burst creates burstPods pods spread over namespaces, burstWorkers at a time, and returns the
// latency of each CREATE and the time the whole burst took.
func burst(b *testing.B, ctx context.Context, namespaces []string) ([]time.Duration, time.Duration) {
	b.Helper()
	round := burstRound.Add(1)
	latencies := make([]time.Duration, burstPods)
	var next atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	for range burstWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= burstPods {
					return
				}
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespaces[i%len(namespaces)], Name: fmt.Sprintf("pod-%d-%d", round, i)},
					Spec: corev1.PodSpec{AutomountServiceAccountToken: ptr.To(false), Containers: []corev1.Container{{Name: "app", Image: "registry.invalid/app:1"}}}}
				t0 := time.Now()
				err := admin.Create(ctx, pod)
				latencies[i] = time.Since(t0)
				if err != nil {
					b.Errorf("create %s/%s: %v", pod.Namespace, pod.Name, err)
				}
			}
		}()
	}
	wg.Wait()
	return latencies, time.Since(start)
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	return sorted[int(p*float64(len(sorted)-1))]
}

// BenchmarkCleanupCreateBurst measures what the cleanup admission's registration of every
// CREATE adds to a burst of pod CREATEs, as a scale from zero makes (#1298): burstPods pods over
// burstNamespaces namespaces, burstWorkers at a time, in namespaces the registration sends and
// in exempt ones, alternating, b.N rounds of each. It reports the p50 and p99 of a CREATE in
// each, and the reads of a namespace the admission adds per second of burst.
func BenchmarkCleanupCreateBurst(b *testing.B) {
	ctx := context.Background()
	sent := make([]string, burstNamespaces)
	for i := range sent {
		sent[i] = fmt.Sprintf("%sburst-sent-%d", fixturePrefix(), i)
	}
	for _, ns := range append(slices.Clone(sent), burstBaseline()...) {
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil && !apierrors.IsAlreadyExists(err) {
			b.Fatal(err)
		}
	}
	// One round of each, not measured, warms the connections and the webhook client.
	burst(b, ctx, burstBaseline())
	burst(b, ctx, sent)
	namespaceReadMu.Lock()
	namespaceReadTimes = nil
	namespaceReadMu.Unlock()
	var base, through []time.Duration
	var reads int64
	var elapsed, baseElapsed time.Duration
	b.ResetTimer()
	for range b.N {
		l, d := burst(b, ctx, burstBaseline())
		baseElapsed += d
		base = append(base, l...)
		before := namespaceReadCount.Load()
		l, d = burst(b, ctx, sent)
		reads += namespaceReadCount.Load() - before
		elapsed += d
		through = append(through, l...)
	}
	b.StopTimer()
	namespaceReadMu.Lock()
	readTimes := slices.Clone(namespaceReadTimes)
	namespaceReadMu.Unlock()
	slices.Sort(readTimes)
	b.ReportMetric(float64(percentile(readTimes, 0.5).Microseconds())/1000, "read-p50-ms")
	b.ReportMetric(float64(percentile(readTimes, 0.99).Microseconds())/1000, "read-p99-ms")
	slices.Sort(base)
	slices.Sort(through)
	b.ReportMetric(float64(percentile(base, 0.5).Microseconds())/1000, "base-p50-ms")
	b.ReportMetric(float64(percentile(base, 0.99).Microseconds())/1000, "base-p99-ms")
	b.ReportMetric(float64(percentile(through, 0.5).Microseconds())/1000, "sent-p50-ms")
	b.ReportMetric(float64(percentile(through, 0.99).Microseconds())/1000, "sent-p99-ms")
	b.ReportMetric(float64(reads)/float64(len(through)), "reads/create")
	b.ReportMetric(float64(reads)/elapsed.Seconds(), "reads/s")
	b.ReportMetric(float64(len(base))/baseElapsed.Seconds(), "base-creates/s")
	b.ReportMetric(float64(len(through))/elapsed.Seconds(), "sent-creates/s")
}
