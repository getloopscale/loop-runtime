// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func admissionOf(id string) Admission {
	return Admission{Operation: id, Resource: "services", Namespace: "env", Name: id, UID: "u-" + typesUID(id)}
}

// TestTheFenceAdmitsAnOpenCreateOnceForItsObject: the webhook's admission of an open CREATE
// succeeds once per object; a second request of the same operation for another object, a
// request for another object than the operation names, an ended operation and a non-CREATE
// are all refused.
func TestTheFenceAdmitsAnOpenCreateOnceForItsObject(t *testing.T) {
	ctx := context.Background()
	j := newJournal(t, fake.NewClientBuilder().Build())
	for _, o := range []Operation{op("a", OpCreate, 1), op("b", OpCreate, 1), op("d", OpDelete, 1)} {
		if err := j.Begin(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.Admit(ctx, admissionOf("a")); err != nil {
		t.Fatalf("admission of an open CREATE: %v", err)
	}
	if err := j.Admit(ctx, admissionOf("a")); err != nil {
		t.Errorf("the same request admitted again (the API server retried the webhook): %v", err)
	}
	other := admissionOf("a")
	other.UID = "u-other"
	if err := j.Admit(ctx, other); !errors.Is(err, ErrNotOpen) {
		t.Errorf("a second object for one operation: err = %v, want ErrNotOpen", err)
	}
	elsewhere := admissionOf("b")
	elsewhere.Name = "not-b"
	if err := j.Admit(ctx, elsewhere); !errors.Is(err, ErrNotOpen) {
		t.Errorf("a request for another object than the operation's: err = %v, want ErrNotOpen", err)
	}
	if err := j.Admit(ctx, admissionOf("d")); !errors.Is(err, ErrNotOpen) {
		t.Errorf("admission of a DELETE operation: err = %v, want ErrNotOpen", err)
	}
	if err := j.Admit(ctx, admissionOf("never")); !errors.Is(err, ErrNotOpen) {
		t.Errorf("admission of an operation never begun: err = %v, want ErrNotOpen", err)
	}
	if err := j.Complete(ctx, "b", nil); err != nil {
		t.Fatal(err)
	}
	if err := j.Admit(ctx, admissionOf("b")); !errors.Is(err, ErrNotOpen) {
		t.Errorf("admission of an ended operation: err = %v, want ErrNotOpen", err)
	}
}

// TestAnAbortedCreateIsRefusedAtAdmission: the recovery aborts an open CREATE; a late request
// of it is then refused, and the operation is no longer pending.
func TestAnAbortedCreateIsRefusedAtAdmission(t *testing.T) {
	ctx := context.Background()
	j := newJournal(t, fake.NewClientBuilder().Build())
	if err := j.Begin(ctx, op("a", OpCreate, 1)); err != nil {
		t.Fatal(err)
	}
	if err := j.Abort(ctx, "a"); err != nil {
		t.Fatalf("abort of an open CREATE: %v", err)
	}
	if err := j.Admit(ctx, admissionOf("a")); !errors.Is(err, ErrNotOpen) {
		t.Errorf("late request after the abort: err = %v, want ErrNotOpen", err)
	}
	pending, err := j.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Errorf("the aborted CREATE is still pending: %+v", pending)
	}
}

// TestAnAbortLosesToAnAdmittedCreate: once the webhook admitted the CREATE, the abort is
// refused and the operation stays pending until its terminal evidence; Complete then clears
// the admission with it.
func TestAnAbortLosesToAnAdmittedCreate(t *testing.T) {
	ctx := context.Background()
	j := newJournal(t, fake.NewClientBuilder().Build())
	if err := j.Begin(ctx, op("a", OpCreate, 1)); err != nil {
		t.Fatal(err)
	}
	if err := j.Admit(ctx, admissionOf("a")); err != nil {
		t.Fatal(err)
	}
	if err := j.Abort(ctx, "a"); !errors.Is(err, ErrAdmitted) {
		t.Fatalf("abort after the admission: err = %v, want ErrAdmitted", err)
	}
	pending, err := j.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending = %+v, want the admitted CREATE kept", pending)
	}
	if err := j.Complete(ctx, "a", nil); err != nil {
		t.Fatal(err)
	}
	if _, admitted, err := j.Admitted(ctx, "a"); err != nil || admitted {
		t.Errorf("admitted = %v err %v after Complete, want the admission cleared", admitted, err)
	}
}

// TestAdmitAndAbortRaceOnTheJournal: each side reads the operation open, and the other side
// writes between that read and its own write. The write that lands second conflicts, reads
// again and decides on what is stored: exactly one of the two wins.
func TestAdmitAndAbortRaceOnTheJournal(t *testing.T) {
	for _, admitFirst := range []bool{true, false} {
		name := map[bool]string{true: "admission lands first", false: "abort lands first"}[admitFirst]
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			var other *ConfigMapJournal
			raced := false
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					cm, ok := obj.(*corev1.ConfigMap)
					if ok && !raced {
						_, admitting := cm.Data[prefixAdmitted+"a"]
						_, aborting := cm.Data[prefixPending+"a"]
						aborting = !aborting
						// The side that loses is the one whose write is about to go out: the
						// other side lands in between.
						if (admitFirst && aborting) || (!admitFirst && admitting) {
							raced = true
							var err error
							if admitFirst {
								err = other.Admit(ctx, admissionOf("a"))
							} else {
								err = other.Abort(ctx, "a")
							}
							if err != nil {
								return err
							}
						}
					}
					return cl.Update(ctx, obj, opts...)
				},
			}).Build()
			j := newJournal(t, c)
			other = &ConfigMapJournal{Client: c, Reader: c, Namespace: j.Namespace, Name: j.Name}
			if err := j.Begin(ctx, op("a", OpCreate, 1)); err != nil {
				t.Fatal(err)
			}
			var err error
			if admitFirst {
				err = j.Abort(ctx, "a")
			} else {
				err = j.Admit(ctx, admissionOf("a"))
			}
			if !raced {
				t.Fatal("the interleaving did not happen")
			}
			_, admitted, aerr := j.Admitted(ctx, "a")
			if aerr != nil {
				t.Fatal(aerr)
			}
			pending, perr := j.Pending(ctx)
			if perr != nil {
				t.Fatal(perr)
			}
			if admitFirst {
				if !errors.Is(err, ErrAdmitted) || !admitted || len(pending) != 1 {
					t.Errorf("abort err = %v, admitted = %v, pending = %d: want the abort refused and the CREATE kept admitted", err, admitted, len(pending))
				}
			} else {
				if !errors.Is(err, ErrNotOpen) || admitted || len(pending) != 0 {
					t.Errorf("admission err = %v, admitted = %v, pending = %d: want the admission refused and the CREATE aborted", err, admitted, len(pending))
				}
			}
		})
	}
}
