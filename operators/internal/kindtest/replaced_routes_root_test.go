// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// A revision whose routes changed runs a new routes root, so the cell writes its IngressRoute
// beside the one of the routes root it replaces, with the same host and the same priority. Once
// the revision is confirmed, every router serves the host from the new revision's instance:
// the IngressRoute of the replaced routes root, which still leads to the old instance, does not
// keep any router on it: the operator retires that routes root first. Two changes of the
// routes, so the names of the two IngressRoutes compare both ways.
func TestEveryRouterServesTheNewRoutesRootOnceItsRevisionIsConfirmed(t *testing.T) {
	e := newSequenceEnv(t, "reroute")
	host := "reroute-" + runID + ".example"
	o := newPromotionOperator(t, e)
	all := probeOn(t, "!"+heldLabel)
	for _, rev := range []int64{1, 2, 3} {
		digit := string(rune('0' + rev))
		e.writeSnapshot(t, rev, routedSnapshot(t, e.ns, host, strings.Repeat(digit, 64), strings.Repeat(digit, 64)))
		o.prepare(t, rev)
		o.pass(t)
		var list unstructured.UnstructuredList
		list.SetGroupVersionKind(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "IngressRouteList"})
		if err := admin.List(context.Background(), &list, client.InNamespace(e.ns)); err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, r := range list.Items {
			names = append(names, r.GetName())
		}
		t.Logf("revision %d confirmed; the namespace holds IngressRoutes %v", rev, names)
		// The operator's passes retire the replaced routes root, whose IngressRoute the
		// routers serve while it is there, before anything else.
		route := routes.Served{Namespace: e.ns, Hosts: []string{host}, Revision: rev}
		deadline := time.Now().Add(3 * time.Minute)
		for {
			o.pass(t)
			err := all.Serves(context.Background(), route)
			if err == nil {
				break
			}
			if !errors.Is(err, routes.ErrNotConverged) || time.Now().After(deadline) {
				t.Fatalf("every router serves the host from revision %s once it is confirmed: %v", digit, err)
			}
			time.Sleep(time.Second)
		}
	}
}
