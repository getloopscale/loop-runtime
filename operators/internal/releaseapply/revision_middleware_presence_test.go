// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// missingMiddlewares watches every IngressRoute the operator writes and keeps each Middleware
// one of its routes names that the namespace does not hold when the write is sent. Traefik
// disables a router whose Middleware is missing, so each of them is a route that stops serving.
type missingMiddlewares struct {
	mu      sync.Mutex
	missing []string
}

func (m *missingMiddlewares) refuse(req *http.Request) error {
	if !strings.Contains(req.URL.Path, "/ingressroutes/") || req.GetBody == nil {
		return nil
	}
	body, err := req.GetBody()
	if err != nil {
		return err
	}
	doc, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	var route map[string]any
	if err := json.Unmarshal(doc, &route); err != nil {
		return nil // not a whole object: nothing it names is written
	}
	ns, _, _ := unstructured.NestedString(route, "metadata", "namespace")
	rules, _, _ := unstructured.NestedSlice(route, "spec", "routes")
	for _, rule := range rules {
		refs, _, _ := unstructured.NestedSlice(rule.(map[string]any), "middlewares")
		for _, ref := range refs {
			name, _ := ref.(map[string]any)["name"].(string)
			var mw unstructured.Unstructured
			mw.SetGroupVersionKind(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"})
			err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &mw)
			if apierrors.IsNotFound(err) {
				m.mu.Lock()
				m.missing = append(m.missing, name)
				m.mu.Unlock()
			} else if err != nil {
				return fmt.Errorf("read Middleware %s/%s: %w", ns, name, err)
			}
		}
	}
	return nil
}

func (m *missingMiddlewares) names() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.missing...)
}

// No pass writes a route that names a revision Middleware the namespace does not hold: not the
// first deploy, which writes the routes root before the workload root, and not a revision whose
// workload changed while the confirmed instance, rendered by an API that put no revision
// Middleware in it, still serves the route.
func TestNoRouteNamesARevisionMiddlewareTheNamespaceDoesNotHold(t *testing.T) {
	imageA, imageB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for what, first := range map[string]func(t *testing.T, ns string) []byte{
		"the first deploy of a server":                      func(t *testing.T, ns string) []byte { return servedSnapshot(t, ns, imageA) },
		"a changed workload beside an instance without one": func(t *testing.T, ns string) []byte { return imageSnapshot(t, ns, imageA) },
	} {
		t.Run(what, func(t *testing.T) {
			watch := &missingMiddlewares{}
			f := effectsFor(t, faults{refuse: watch.refuse, snapshot: func(ns string) []byte { return first(t, ns) }})
			ctx, env := context.Background(), releaseapply.Environment(f.release)
			key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
			if _, err := f.applier.Apply(ctx, intended(t, key)); err != nil {
				t.Fatalf("the pass of revision 1: %v", err)
			}
			if err := f.roots.Confirm(ctx, env, f.applier.Generation, 1); err != nil {
				t.Fatalf("confirm revision 1: %v", err)
			}
			if _, err := f.applier.Apply(ctx, intended(t, key)); err != nil {
				t.Fatalf("the pass of the confirmed revision 1: %v", err)
			}
			f.deliver(t, 2, servedSnapshot(t, f.release.Namespace, imageB))
			if _, err := f.applier.Apply(ctx, intended(t, key)); err != nil {
				t.Fatalf("the pass that prepares revision 2: %v", err)
			}
			if got := watch.names(); len(got) != 0 {
				t.Fatalf("the operator wrote a route naming Middlewares %v, which the namespace did not hold", got)
			}
			if c := meta.FindStatusCondition(read(t, key).Status.Conditions, loopruntimev1.TypeStalled); c != nil && c.Status == metav1.ConditionTrue {
				t.Fatalf("revision 2 stalled: %s: %s", c.Reason, c.Message)
			}
		})
	}
}

// servedSnapshot is imageSnapshot as the API renders a server: its workload holds the revision
// Middleware, the last of its stable route.
func servedSnapshot(t *testing.T, namespace, digest string) []byte {
	t.Helper()
	s, err := celldelivery.ParseSnapshot(imageSnapshot(t, namespace, digest))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range s.Objects {
		if o.Manifest["kind"] != "IngressRoute" {
			continue
		}
		for _, r := range o.Manifest["spec"].(map[string]any)["routes"].([]any) {
			r.(map[string]any)["middlewares"] = []any{map[string]any{"name": "web-revision", "namespace": namespace}}
		}
	}
	s.Objects = append(s.Objects, celldelivery.SnapshotObject{Root: "web-workload", Manifest: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
		"metadata": map[string]any{"name": "web-revision", "namespace": namespace},
		"spec":     map[string]any{"headers": map[string]any{"customResponseHeaders": map[string]any{celldelivery.RevisionHeader: ""}}},
	}})
	// In the canonical order: root, apiVersion, kind, name.
	key := func(o celldelivery.SnapshotObject) string {
		return strings.Join([]string{o.Root, o.Manifest["apiVersion"].(string), o.Manifest["kind"].(string),
			o.Manifest["metadata"].(map[string]any)["name"].(string)}, "\x00")
	}
	slices.SortFunc(s.Objects, func(a, b celldelivery.SnapshotObject) int { return strings.Compare(key(a), key(b)) })
	b, err := celldelivery.EncodeSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("the served snapshot of image %s: %v", digest, err)
	}
	return b
}
