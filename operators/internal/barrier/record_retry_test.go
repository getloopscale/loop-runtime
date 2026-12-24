// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilwait "k8s.io/apimachinery/pkg/util/wait"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

type writerKey struct{}

// recordTrace keeps, for each writer, the time of each read of the record and whether the
// write that followed it conflicted.
type recordTrace struct {
	mu    sync.Mutex
	reads map[int][]time.Time
	lost  map[int][]bool
}

func (tr *recordTrace) client(base client.WithWatch) client.Client {
	return interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if w, ok := ctx.Value(writerKey{}).(int); ok {
				tr.mu.Lock()
				tr.reads[w] = append(tr.reads[w], time.Now())
				tr.mu.Unlock()
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			err := c.Update(ctx, obj, opts...)
			if w, ok := ctx.Value(writerKey{}).(int); ok {
				tr.mu.Lock()
				tr.lost[w] = append(tr.lost[w], apierrors.IsConflict(err))
				tr.mu.Unlock()
			}
			return err
		},
	})
}

// Five writers admit their attempts into one record at once (#1490). Each write is
// conditional on the record it read, so all but one conflict and read again. A writer that
// lost waits before it reads again, the wait growing after each loss: reading again at once
// turns five writers into a storm of reads and writes of one object, which held the fence's
// answer up to 8 s of its 10 s timeout. Every attempt still lands.
func TestFiveWritersOnOneRecordWaitAfterEachConflict(t *testing.T) {
	const writers, perWriter = 5, 10
	ctx := context.Background()
	scheme := clientScheme(t)
	tr := &recordTrace{reads: map[int][]time.Time{}, lost: map[int][]bool{}}
	cl := tr.client(fake.NewClientBuilder().WithScheme(scheme).Build())
	first := 20 * time.Millisecond
	s := &barrier.Store{Client: cl, Namespace: "loop-runtime-system", Exempt: barrier.ExemptNamespaces("loop-runtime-system"),
		Retry: utilwait.Backoff{Duration: first, Factor: 2, Jitter: 0.5, Cap: 200 * time.Millisecond, Steps: 1 << 30}}
	const env = "shop-production"
	if err := s.Open(ctx, env, 1, "loop-runtime-acme-shop-production"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, writers*perWriter)
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wctx := context.WithValue(ctx, writerKey{}, w)
			for i := range perWriter {
				a := barrier.Attempt{ID: fmt.Sprintf("w%d-%d", w, i), Verb: barrier.VerbCreate, Version: "v1", Resource: "configmaps",
					Namespace: "loop-runtime-acme-shop-production", Name: fmt.Sprintf("w%d-%d", w, i), Generation: 1}
				if err := s.Admit(wctx, env, a); err != nil {
					errs <- fmt.Errorf("writer %d attempt %d: %w", w, i, err)
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	r, err := s.Get(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(r.PendingIDs()); got != writers*perWriter {
		t.Errorf("%d attempts on record, want %d", got, writers*perWriter)
	}
	conflicts := 0
	for w := range writers {
		reads, lost := tr.reads[w], tr.lost[w]
		// A conflict between reads k and k+1 must be followed by a wait of at least the
		// first backoff step: Jitter only adds to it.
		for k := 0; k+1 < len(reads) && k < len(lost); k++ {
			if !lost[k] {
				continue
			}
			conflicts++
			if gap := reads[k+1].Sub(reads[k]); gap < first {
				t.Errorf("writer %d read the record again %v after a conflict, want at least %v", w, gap, first)
				break
			}
		}
	}
	if conflicts == 0 {
		t.Fatal("no write conflicted: the five writers never met on the record")
	}
}

// A writer that keeps losing on the record stops with its context, and the error names the
// attempts it made, so a refusal at the webhook's timeout says it was contention.
func TestARecordWriteThatKeepsConflictingStopsWithItsContext(t *testing.T) {
	scheme := clientScheme(t)
	base := fake.NewClientBuilder().WithScheme(scheme).Build()
	cl := interceptor.NewClient(base, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), errors.New("injected"))
		},
	})
	s := &barrier.Store{Client: cl, Namespace: "loop-runtime-system", Exempt: barrier.ExemptNamespaces("loop-runtime-system"),
		Retry: utilwait.Backoff{Duration: 10 * time.Millisecond, Factor: 2, Jitter: 0.1, Cap: 40 * time.Millisecond, Steps: 1 << 30}}
	const env = "shop-production"
	if err := s.Open(context.Background(), env, 1, "loop-runtime-acme-shop-production"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err := s.Admit(ctx, env, barrier.Attempt{ID: "a", Verb: barrier.VerbCreate, Version: "v1", Resource: "configmaps", Namespace: "loop-runtime-acme-shop-production", Name: "x", Generation: 1})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Admit = %v, want the context's deadline", err)
	}
	if !strings.Contains(err.Error(), " attempts") {
		t.Errorf("the error %q does not say how many attempts were made", err)
	}
}

// clientScheme holds the core types the record is stored in.
func clientScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}
