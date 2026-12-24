// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrierserver_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/barrierserver"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
	"github.com/getloopscale/loop-runtime/operators/internal/exclusion"
	"github.com/getloopscale/loop-runtime/operators/internal/webhooktest"
)

// timed records how long the handler of each path takes to answer a review.
type timed struct {
	next http.Handler
	mu   sync.Mutex
	took map[string][]time.Duration
}

func (h *timed) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	h.next.ServeHTTP(w, r)
	d := time.Since(start)
	h.mu.Lock()
	h.took[r.URL.Path] = append(h.took[r.URL.Path], d)
	h.mu.Unlock()
}

// quantiles are the median, the 99th percentile and the slowest of ds.
func quantiles(ds []time.Duration) string {
	if len(ds) == 0 {
		return "no sample"
	}
	s := slices.Clone(ds)
	slices.Sort(s)
	at := func(q float64) time.Duration { return s[int(q*float64(len(s)-1))] }
	return fmt.Sprintf("n=%d p50=%v p99=%v max=%v", len(s), at(0.50).Round(time.Microsecond), at(0.99).Round(time.Microsecond), s[len(s)-1].Round(time.Microsecond))
}

// loadRig starts an API server, the barrier's server and its registrations, with environments
// whose records are open, and returns a load to run against them. Each load sends 2000
// CREATEs from 100 parallel clients in two streams:
//   - the operator writes through the barrier, as barrier.Writer does: the fence admits each
//     attempt into its environment's record, a read and an update of that record. envOf
//     names the record each of the 50 operator clients writes to;
//   - the platform's admin writes in the same namespaces, which the cleanup admission and
//     the exclusion review (the exclusion refuses them, as it refuses every writer but the
//     operator there).
//
// Every CREATE must reach every handler registered for it: the handlers count their reviews.
// No CREATE may be refused for a webhook that did not answer. The API server returns only
// the first error of the webhooks it calls in parallel, so the admin's stream, which the
// exclusion refuses, could hide a timeout of the cleanup admission; the operator's stream
// cannot, as every webhook it is sent admits it. The latencies, and each registration's
// timeout, are logged and not asserted: a bound in time would depend on the machine.
func loadRig(t testing.TB) func(t testing.TB, envOf func(worker int) int) {
	const (
		environments = 50
		workers      = 50
		perWorker    = 20
	)
	env := &envtest.Environment{}
	restCfg, err := envtestguard.Start(env)
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	unthrottled := func(c *rest.Config) *rest.Config {
		c = rest.CopyConfig(c)
		c.QPS, c.Burst = -1, 0
		return c
	}
	admin, err := client.New(unthrottled(restCfg), client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	opUser, err := env.AddUser(envtest.User{Name: operator, Groups: []string{"system:masters"}}, restCfg)
	if err != nil {
		t.Fatal(err)
	}
	op, err := client.New(unthrottled(opUser.Config()), client.Options{})
	if err != nil {
		t.Fatal(err)
	}

	cfg := barrierserver.Config{
		Operator:         operator,
		SystemCreators:   barrier.SystemCreators,
		Namespace:        "loop-runtime-system",
		ExemptNamespaces: []string{"cert-manager", "cosign-system"},
	}
	live, err := barrierserver.NewLiveClient(unthrottled(restCfg))
	if err != nil {
		t.Fatal(err)
	}
	h, err := barrierserver.Handler(cfg, live)
	if err != nil {
		t.Fatal(err)
	}
	tm := &timed{next: h, took: map[string][]time.Duration{}}
	srv := webhooktest.Serve(t, tm)
	regs, err := barrierserver.Registrations(cfg, func(path string) admissionregistrationv1.WebhookClientConfig {
		url := srv.Base + path
		return admissionregistrationv1.WebhookClientConfig{URL: &url, CABundle: srv.CA}
	})
	if err != nil {
		t.Fatal(err)
	}
	// The timeout of the registration that reviews this load's CREATEs on each path, for the
	// log: the operator's fence, the cleanup admission's creates and the exclusion's objects.
	// A path also serves registrations with other timeouts (the system creators' is 3s),
	// which these writes are not sent to.
	reviewer := map[string]string{
		barrierserver.BarrierPath:   barrier.WebhookName,
		barrierserver.CleanupPath:   "creates." + barrier.CleanupWebhookName,
		barrierserver.ExclusionPath: "objects." + exclusion.WebhookName,
	}
	timeout := map[string]time.Duration{}
	for _, reg := range regs {
		for _, hook := range reg.Webhooks {
			for path, name := range reviewer {
				if hook.Name == name {
					timeout[path] = time.Duration(*hook.TimeoutSeconds) * time.Second
				}
			}
		}
	}
	for path, name := range reviewer {
		if timeout[path] == 0 {
			t.Fatalf("no registration %s on %s", name, path)
		}
	}

	ctx := context.Background()
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cfg.Namespace}}); err != nil {
		t.Fatal(err)
	}
	records := &barrier.Store{Client: admin, Namespace: cfg.Namespace, Exempt: cfg.Exempt()}
	names := make([]string, environments)
	for i := range names {
		names[i] = fmt.Sprintf("acme-shop-e%d", i)
		ns := "loop-runtime-" + names[i]
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: map[string]string{barrier.EnvironmentLabel: names[i]}}}); err != nil {
			t.Fatal(err)
		}
		if err := records.Open(ctx, names[i], 1, ns); err != nil {
			t.Fatal(err)
		}
	}
	for i := range regs {
		if err := admin.Create(ctx, &regs[i]); err != nil {
			t.Fatal(err)
		}
	}
	writers := make([]*barrier.Writer, environments)
	for i := range writers {
		writers[i] = &barrier.Writer{Client: op, Record: &barrier.Store{Client: op, Namespace: cfg.Namespace, Exempt: cfg.Exempt()}, Environment: names[i], Generation: 1}
	}
	cm := func(i int, prefix string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "loop-runtime-" + names[i], GenerateName: prefix}}
	}
	// The registrations are in force once the operator's write reaches the fence: it is
	// written after the others, through the same watch of the API server.
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, _ = writers[0].Create(ctx, cm(0, "warm-"))
		tm.mu.Lock()
		reached := len(tm.took[barrierserver.BarrierPath]) > 0 && len(tm.took[barrierserver.CleanupPath]) > 0 && len(tm.took[barrierserver.ExclusionPath]) > 0
		tm.mu.Unlock()
		if reached {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the registrations are not in force after 30s")
		}
		time.Sleep(50 * time.Millisecond)
	}
	tm.mu.Lock()
	tm.took = map[string][]time.Duration{}
	tm.mu.Unlock()

	return func(t testing.TB, envOf func(worker int) int) {
		type result struct {
			who  string
			took time.Duration
			err  error
		}
		results := make(chan result, 2*workers*perWorker)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				for i := 0; i < perWorker; i++ {
					start := time.Now()
					_, err := writers[envOf(w)].Create(ctx, cm(envOf(w), "operator-"))
					results <- result{"operator", time.Since(start), err}
				}
			}()
			go func() {
				defer wg.Done()
				for i := 0; i < perWorker; i++ {
					start := time.Now()
					err := admin.Create(ctx, cm(envOf(w), "admin-"))
					results <- result{"admin", time.Since(start), err}
				}
			}()
		}
		start := time.Now()
		wg.Wait()
		close(results)
		wall := time.Since(start)

		took := map[string][]time.Duration{}
		verdicts := map[string]map[string]int{"admin": {}, "operator": {}}
		for r := range results {
			took[r.who] = append(took[r.who], r.took)
			switch {
			case r.err == nil:
				verdicts[r.who]["admitted"]++
			case strings.Contains(r.err.Error(), "failed calling webhook") || apierrors.IsTimeout(r.err) || errors.Is(r.err, context.DeadlineExceeded):
				t.Errorf("a %s CREATE under load was refused because a webhook did not answer: %v", r.who, r.err)
				verdicts[r.who]["unanswered"]++
			default:
				verdicts[r.who]["refused by a handler"]++
			}
		}
		n := workers * perWorker
		t.Logf("%d CREATEs from %d parallel clients in %v", 2*n, 2*workers, wall.Round(time.Millisecond))
		for _, who := range []string{"admin", "operator"} {
			t.Logf("CREATE as %s: %s, verdicts %v", who, quantiles(took[who]), verdicts[who])
		}
		// The fence admits every write, its update of a shared record retried on a conflict,
		// never refused for it.
		if got := verdicts["operator"]["admitted"]; got != n {
			t.Errorf("the barrier admitted %d of the operator's %d writes", got, n)
		}
		tm.mu.Lock()
		defer func() {
			tm.took = map[string][]time.Duration{}
			tm.mu.Unlock()
		}()
		// The fence reviews the operator's CREATEs; the cleanup admission and the exclusion
		// review both streams'. The scale guard is sent none of them.
		want := map[string]int{barrierserver.BarrierPath: n, barrierserver.CleanupPath: 2 * n, barrierserver.ExclusionPath: 2 * n, barrierserver.ScaleGuardPath: 0}
		for _, path := range []string{barrierserver.BarrierPath, barrierserver.CleanupPath, barrierserver.ExclusionPath, barrierserver.ScaleGuardPath} {
			ds := tm.took[path]
			t.Logf("handler %s (timeout %v): %s", path, timeout[path], quantiles(ds))
			if len(ds) != want[path] {
				t.Errorf("handler %s reviewed %d CREATEs, want %d: a CREATE skipped a registration", path, len(ds), want[path])
			}
		}
	}
}

// The registrations answer every review while many CREATEs arrive at once (#1407), each
// operator client on a record of its own: the fence's update of a record meets no other.
func TestTheBarrierAnswersEveryReviewUnderParallelCreates(t *testing.T) {
	loadRig(t)(t, func(w int) int { return w })
}

// BenchmarkTheFenceWithFiveWritersPerRecord measures the fence when five operator clients
// share each record, whose updates then conflict and are read again (#1490). Its latency
// depends on the machine: it is measured here, with go test -bench, and never asserted.
func BenchmarkTheFenceWithFiveWritersPerRecord(b *testing.B) {
	load := loadRig(b)
	// The API server's start, the records and the warm-up are not the load.
	b.ResetTimer()
	for range b.N {
		load(b, func(w int) int { return w % 10 })
	}
}
