// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func typesUID(s string) types.UID { return types.UID(s) }

func newJournal(t *testing.T, c client.Client) *ConfigMapJournal {
	t.Helper()
	j := &ConfigMapJournal{Client: c, Reader: c, Namespace: "loop-runtime-system", Name: "journal-env"}
	if err := j.Open(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	return j
}

func op(id string, kind OpKind, generation int64) Operation {
	return Operation{ID: id, Kind: kind, Generation: generation, Resource: "services",
		Ref: ObjectRef{GVK: gvkServiceTest, Namespace: "env", Name: id, ResourceVersion: "1"}}
}

// Codex on #1074: a missing ConfigMap read as an empty journal, so losing it erased every
// operation in flight.
func TestMissingJournalIsNotAnEmptyJournal(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	j := &ConfigMapJournal{Client: c, Reader: c, Namespace: "loop-runtime-system", Name: "journal-env"}
	ctx := context.Background()
	if _, err := j.Pending(ctx); !errors.Is(err, ErrJournalMissing) {
		t.Errorf("Pending on a missing journal: err = %v, want ErrJournalMissing", err)
	}
	if _, err := j.Inventory(ctx); !errors.Is(err, ErrJournalMissing) {
		t.Errorf("Inventory on a missing journal: err = %v, want ErrJournalMissing", err)
	}
	if err := j.Begin(ctx, op("a", OpCreate, 1)); !errors.Is(err, ErrJournalMissing) {
		t.Errorf("Begin on a missing journal: err = %v, want ErrJournalMissing (it must not create one)", err)
	}
}

func TestJournalKeepsAnOperationUntilItCompletes(t *testing.T) {
	ctx := context.Background()
	j := newJournal(t, fake.NewClientBuilder().Build())
	if err := j.Begin(ctx, op("a", OpCreate, 1)); err != nil {
		t.Fatal(err)
	}
	if err := j.Begin(ctx, op("b", OpDelete, 1)); err != nil {
		t.Fatal(err)
	}
	rec := &Record{Kind: "Service", Namespace: "env", Name: "a", UID: "u-a", OwnerUID: "o", Revision: 1, Operation: "a"}
	if err := j.Complete(ctx, "a", rec); err != nil {
		t.Fatal(err)
	}
	pending, err := j.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ID != "b" {
		t.Fatalf("after completing a, pending = %+v", pending)
	}
	creates, err := j.Creates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := creates["a"]; !ok || len(creates) != 1 {
		t.Errorf("creates = %v, want only the CREATE a", creates)
	}
	inv, err := j.Inventory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if inv["u-a"] != *rec {
		t.Errorf("inventory = %+v, want the record of u-a", inv)
	}
}

// Codex counterexample 3 on #1074: nothing serialized the end of a generation with the start
// of an operation, so a CREATE could start after the absence check had begun. Closing refuses
// every operation of the generation but DELETE, and a stale generation refuses everything.
func TestClosedGenerationRefusesEveryWriteButDelete(t *testing.T) {
	ctx := context.Background()
	j := newJournal(t, fake.NewClientBuilder().Build())
	if err := j.Close(ctx, 1); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []OpKind{OpCreate, OpApply, OpPatch} {
		if err := j.Begin(ctx, op("x-"+string(kind), kind, 1)); !errors.Is(err, ErrGenerationClosed) {
			t.Errorf("a %s in a closing generation: err = %v, want ErrGenerationClosed", kind, err)
		}
	}
	if err := j.Begin(ctx, op("d", OpDelete, 1)); err != nil {
		t.Errorf("a DELETE in a closing generation: %v", err)
	}
	if err := j.Begin(ctx, op("old", OpDelete, 0)); !errors.Is(err, ErrStaleGeneration) {
		t.Errorf("an operation of an earlier generation: err = %v, want ErrStaleGeneration", err)
	}
}

// Begin reads the journal open, and the generation closes before its write lands. The write
// is conditional on what Begin read, so it conflicts, Begin reads again, finds the generation
// closing and refuses. The refused CREATE is never sent.
func TestCloseAndBeginAreSerializedOnTheJournal(t *testing.T) {
	ctx := context.Background()
	var closer *ConfigMapJournal
	closed := false
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			cm, ok := obj.(*corev1.ConfigMap)
			if ok && !closed && cm.Data[prefixPending+"late"] != "" {
				// Between Begin's read and its write, the tenant controller closes the
				// generation.
				closed = true
				if err := closer.Close(ctx, 1); err != nil {
					return err
				}
			}
			return cl.Update(ctx, obj, opts...)
		},
	}).Build()
	j := newJournal(t, c)
	closer = &ConfigMapJournal{Client: c, Reader: c, Namespace: j.Namespace, Name: j.Name}

	err := j.Begin(ctx, op("late", OpCreate, 1))
	if !closed {
		t.Fatal("the interleaving did not happen")
	}
	if !errors.Is(err, ErrGenerationClosed) {
		t.Fatalf("Begin that read Open while the generation closed: err = %v, want ErrGenerationClosed", err)
	}
	pending, err := j.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Errorf("the refused operation is recorded: %+v", pending)
	}
}

func TestOpenRefusesAnotherGenerationsJournal(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()
	j := newJournal(t, c)
	if err := j.Open(ctx, 1); err != nil {
		t.Errorf("opening the same generation again: %v", err)
	}
	if err := j.Open(ctx, 2); err == nil {
		t.Error("a journal of generation 1 was accepted as generation 2")
	}
	if err := j.Close(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := j.Open(ctx, 1); err == nil {
		t.Error("a closing generation was opened again")
	}
}
