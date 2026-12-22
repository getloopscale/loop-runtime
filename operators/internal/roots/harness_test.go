// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package roots_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// The tests run the roots against a real API server and etcd (envtest, the versions the
// operator-admission job of .github/workflows/ci.yml installs). No controller runs: the
// tests play the garbage collector where a test needs it. Every root is a ConfigMap of the
// environment's namespace.

const platformNamespace = "loop-runtime-system"

var (
	scheme   = runtime.NewScheme()
	admin    client.Client
	dyn      dynamic.Interface
	rootsGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
)

func TestMain(m *testing.M) {
	code, err := run(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(code)
}

func run(m *testing.M) (int, error) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return 0, errors.New("KUBEBUILDER_ASSETS is not set: install the envtest binaries with setup-envtest (see the operator-admission job in .github/workflows/ci.yml)")
	}
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return 0, err
	}
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		return 0, fmt.Errorf("start envtest: %w", err)
	}
	defer func() { _ = env.Stop() }()
	if admin, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return 0, err
	}
	if dyn, err = dynamic.NewForConfig(cfg); err != nil {
		return 0, err
	}
	if err := admin.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: platformNamespace}}); err != nil {
		return 0, err
	}
	return m.Run(), nil
}

func store() *roots.Store { return &roots.Store{Client: admin, Namespace: platformNamespace} }

func writes() *barrier.Store { return &barrier.Store{Client: admin, Namespace: platformNamespace} }

func deleter() *roots.Deleter { return &roots.Deleter{Store: store(), Dynamic: dyn} }

// environment creates an application namespace and opens the roots and barrier records of an
// environment of the same name.
func environment(t *testing.T, prefix string) string {
	t.Helper()
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: prefix + "-"}}
	if err := admin.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	if err := store().Open(ctx, ns.Name, ns.Name); err != nil {
		t.Fatal(err)
	}
	if err := writes().Open(ctx, ns.Name, 1); err != nil {
		t.Fatal(err)
	}
	return ns.Name
}

// component declares a root; refs are the components it uses.
func component(name, content string, refs ...string) roots.Component {
	return roots.Component{Name: name, Content: content, GVR: rootsGVR, RefersTo: refs}
}

// revision prepares a revision as generation gen, creates the roots it needs and records them
// ready. It returns the revision's snapshot.
func revision(t *testing.T, env string, gen, rev int64, components ...roots.Component) map[string]string {
	t.Helper()
	ctx := context.Background()
	snapshot, fresh, err := store().Prepare(ctx, env, gen, rev, components)
	if err != nil {
		t.Fatalf("prepare revision %d: %v", rev, err)
	}
	for _, root := range fresh {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: root.Name}}
		if err := admin.Create(ctx, cm); err != nil {
			t.Fatal(err)
		}
		if err := store().Ready(ctx, env, root.Name, cm.UID); err != nil {
			t.Fatal(err)
		}
	}
	return snapshot
}

// confirmed prepares a revision and confirms it.
func confirmed(t *testing.T, env string, gen, rev int64, components ...roots.Component) map[string]string {
	t.Helper()
	snapshot := revision(t, env, gen, rev, components...)
	if err := store().Confirm(context.Background(), env, gen, rev); err != nil {
		t.Fatalf("confirm revision %d: %v", rev, err)
	}
	return snapshot
}

// retire plans and commits the retirement of a root as generation gen.
func retire(t *testing.T, env string, gen int64, name string) {
	t.Helper()
	ctx := context.Background()
	p, err := store().PlanRetire(ctx, env, gen, name, writes())
	if err != nil {
		t.Fatalf("plan the retirement of %s: %v", name, err)
	}
	if err := store().CommitRetire(ctx, p); err != nil {
		t.Fatalf("commit the retirement of %s: %v", name, err)
	}
}

func state(t *testing.T, env, name string) roots.State {
	t.Helper()
	r, err := store().Get(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	return r.Roots[name].State
}

func object(t *testing.T, env, name string) *corev1.ConfigMap {
	t.Helper()
	cm := &corev1.ConfigMap{}
	err := admin.Get(context.Background(), client.ObjectKey{Namespace: env, Name: name}, cm)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return cm
}

// refusedAs requires err to be want, and the root to stay as it was.
func refusedAs(t *testing.T, err, want error, env, name string, st roots.State) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: got %v, want %v", name, err, want)
	}
	if got := state(t, env, name); got != st {
		t.Fatalf("%s is %s after the refusal, want %s", name, got, st)
	}
	if object(t, env, name) == nil {
		t.Fatalf("the object of %s is gone after the refusal", name)
	}
}

// hookedDynamic runs before ahead of every DELETE.
type hookedDynamic struct {
	dynamic.Interface
	before func()
}

func (h hookedDynamic) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return hookedResource{h.Interface.Resource(gvr), h.before}
}

type hookedResource struct {
	dynamic.NamespaceableResourceInterface
	before func()
}

func (h hookedResource) Namespace(ns string) dynamic.ResourceInterface {
	return hookedNamespaced{h.NamespaceableResourceInterface.Namespace(ns), h.before}
}

type hookedNamespaced struct {
	dynamic.ResourceInterface
	before func()
}

func (h hookedNamespaced) Delete(ctx context.Context, name string, opts metav1.DeleteOptions, sub ...string) error {
	h.before()
	return h.ResourceInterface.Delete(ctx, name, opts, sub...)
}
