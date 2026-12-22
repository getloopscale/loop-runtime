// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// routesAnnotation stands, in these tests, for the routes of a routing object: a ConfigMap
// that carries it routes to the Service it names, and one whose value is "unreadable" is a
// route the barrier cannot read.
const routesAnnotation = "barrier-test.runtime.getloopscale.com/routes-to"

func annotatedRoutes(resource metav1.GroupVersionResource, object []byte) ([]barrier.ServiceRef, error) {
	if resource.Resource != "configmaps" {
		return nil, nil
	}
	var obj struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	if err := json.Unmarshal(object, &obj); err != nil {
		return nil, err
	}
	to, ok := obj.Metadata.Annotations[routesAnnotation]
	switch {
	case !ok:
		return nil, nil
	case to == "unreadable":
		return nil, errors.New("the route names no service")
	}
	return []barrier.ServiceRef{{Namespace: obj.Metadata.Namespace, Name: to}}, nil
}

// The barrier puts on record the Services a written route leads to, so that the admission
// checks of the roots can refuse a route to a root that is retiring; a route it cannot read is
// refused.
func TestRouteWritesCarryTheirServices(t *testing.T) {
	env := environment(t, "routes")
	ctx := context.Background()
	w := writer(t, env)
	cm := configMap(env, "route")
	cm.Annotations = map[string]string{routesAnnotation: "srv-r2"}
	// Sent as the writer sends it, and not resolved on its answer, so its attempt stays on
	// record to be read.
	id, err := barrier.NewAttemptID()
	if err != nil {
		t.Fatal(err)
	}
	if err := operatorClient(t).Create(ctx, cm, client.FieldOwner(barrier.FieldManager(1, id))); err != nil {
		t.Fatal(err)
	}
	a, ok := record(t, env).Pending[id]
	if !ok {
		t.Fatalf("the route's write is not on record: %+v", record(t, env).Pending)
	}
	if len(a.Routes) != 1 || a.Routes[0] != (barrier.ServiceRef{Namespace: env, Name: "srv-r2"}) {
		t.Fatalf("the route's attempt carries routes %+v, want %s/srv-r2", a.Routes, env)
	}
	bad := configMap(env, "unreadable")
	bad.Annotations = map[string]string{routesAnnotation: "unreadable"}
	_, err = w.Create(ctx, bad)
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "cannot read the routes") {
		t.Fatalf("a route the barrier cannot read was not refused: %v", err)
	}
}
