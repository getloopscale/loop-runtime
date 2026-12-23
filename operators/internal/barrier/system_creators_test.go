// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

func systemClient(t *testing.T) client.Client {
	t.Helper()
	c, err := client.New(systemCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The root CA publisher creates kube-root-ca.crt in every namespace, naming no owner, so the
// garbage collector never deletes it. A CREATE of it admitted while the environment is open
// can be stored after the namespace is gone, so the barrier keeps it on record until its
// request ends, like a controller's write: the environment does not drain before that, and
// once the environment closes such a CREATE is refused.
func TestSystemCreatorWritesAreFencedInEnvironments(t *testing.T) {
	env := environment(t, "system")
	ctx := context.Background()
	store := &barrier.Store{Client: admin, Namespace: platformNamespace}
	ca := configMap(env, "kube-root-ca.crt")
	if err := systemClient(t).Create(ctx, ca); err != nil {
		t.Fatalf("the system creator's write in an open environment: %v", err)
	}
	pending := pendingFor(t, env, "kube-root-ca.crt")
	if len(pending) != 1 {
		t.Fatalf("the system creator's CREATE is not on record: %+v", record(t, env).Pending)
	}
	if a := pending[0]; a.Writer != systemCreatorName || a.Verb != barrier.VerbCreate || a.UID != ca.UID {
		t.Fatalf("the system creator's attempt is %+v, want a CREATE of UID %s by %s", a, ca.UID, systemCreatorName)
	}
	if err := store.Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if record(t, env).Drained() {
		t.Fatal("the environment drained with the system creator's CREATE still pending")
	}
	err := systemClient(t).Create(ctx, configMap(env, "late-ca"))
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), barrier.WebhookName) {
		t.Fatalf("the system creator's write in a closed environment was not refused by the barrier: %v", err)
	}
	ev, ok := barrier.FromRead(pending[0], ca)
	if !ok {
		t.Fatalf("the stored object does not end the system creator's attempt %+v", pending[0])
	}
	if err := store.Resolve(ctx, env, ev); err != nil {
		t.Fatal(err)
	}
	if !record(t, env).Drained() {
		t.Fatalf("the environment did not drain once the system creator's CREATE ended: %+v", record(t, env).Pending)
	}
}

// Outside the environments a system creator's CREATE passes and is on no record, and in an
// environment the registration sends the barrier only the ServiceAccounts and ConfigMaps the
// system creators make in every namespace: a Secret they create there is on no record either.
func TestSystemCreatorWritesOutsideTheEnvironmentsPass(t *testing.T) {
	ctx := context.Background()
	free := noEnvironment(t, noEnvironmentPrefix)
	if err := systemClient(t).Create(ctx, configMap(free, "kube-root-ca.crt")); err != nil {
		t.Fatalf("the system creator's write outside the environments: %v", err)
	}
	env := environment(t, "system-secret")
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "not-a-system-object"}}
	if err := systemClient(t).Create(ctx, secret); err != nil {
		t.Fatalf("the system creator's Secret in an environment: %v", err)
	}
	if pending := record(t, env).Pending; len(pending) != 0 {
		t.Fatalf("a write the system creators' registration does not select is on record: %+v", pending)
	}
}
