// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/health"
)

// The second deploy of a server on a cell (#1967): revision 2 is proven through its preview
// twin by the cell's own routers while the stable route still leads to revision 1, the API
// activates it only then, the stable route moves to it, and revision 1 is retired. The names
// of the twin, its entry point and its header come from the contract of #1967 through
// preview_contract_test.go alone.

var ingressRoutes = schema.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: "ingressroutes"}

// The workload root of healthSnapshot.
const switchWorkload = "app-workload"

// deploymentRoots lists the OwnershipRoots that control the Deployments of ns: the root of
// each workload instance that runs. The test reads the instances this way rather than from the
// record's naming rule.
func deploymentRoots(t *testing.T, ns string) []string {
	t.Helper()
	list, err := kube(t).AppsV1().Deployments(ns).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var roots []string
	for _, d := range list.Items {
		for _, ref := range d.OwnerReferences {
			if ref.Controller != nil && *ref.Controller && ref.Kind == "OwnershipRoot" && !slices.Contains(roots, ref.Name) {
				roots = append(roots, ref.Name)
			}
		}
	}
	slices.Sort(roots)
	return roots
}

// secondRevisionSnapshot is healthSnapshot with a new workload: another content and another pod
// template, so the cell runs it as an instance of its own rather than reusing revision 1's.
func secondRevisionSnapshot(t *testing.T, ns, image, host string) []byte {
	t.Helper()
	snap, err := celldelivery.ParseSnapshot(healthSnapshot(t, ns, image, host, true))
	if err != nil {
		t.Fatal(err)
	}
	for i, root := range snap.Roots {
		if root.Name == switchWorkload {
			snap.Roots[i].Content = strings.Repeat("b", 64)
		}
	}
	for _, o := range snap.Objects {
		if o.Manifest["kind"] != "Deployment" {
			continue
		}
		containers, _, _ := unstructured.NestedSlice(o.Manifest, "spec", "template", "spec", "containers")
		c := containers[0].(map[string]any)
		c["env"] = []any{map[string]any{"name": "REVISION", "value": "2"}}
		if err := unstructured.SetNestedSlice(o.Manifest, containers, "spec", "template", "spec", "containers"); err != nil {
			t.Fatal(err)
		}
	}
	b, err := celldelivery.EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("the second revision's snapshot: %v", err)
	}
	return b
}

// writeRevision moves the EnvironmentRelease to revision with snapshot, as the delivery agent
// writes a new deploy.
func writeRevision(t *testing.T, ns string, revision int64, snapshot []byte) {
	t.Helper()
	patch, err := json.Marshal(map[string]any{"spec": map[string]any{"revision": revision, "snapshot": snapshot}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adminDyn.Resource(environmentReleases).Namespace(ns).Patch(context.Background(), releaseName, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		t.Fatalf("write revision %d: %v", revision, err)
	}
}

// componentAt is the release's component app when it is recorded for revision.
func componentAt(r *loopruntimev1.EnvironmentRelease, revision int64) (loopruntimev1.ComponentStatus, bool) {
	for _, c := range r.Status.Components {
		if c.Name == "app" && c.Revision == revision {
			return c, true
		}
	}
	return loopruntimev1.ComponentStatus{}, false
}

// readyAt holds once the release is Ready with its component app Ready for revision.
func readyAt(revision int64) func(*loopruntimev1.EnvironmentRelease) bool {
	return func(r *loopruntimev1.EnvironmentRelease) bool {
		c, ok := componentAt(r, revision)
		return ok && c.State == loopruntimev1.ComponentReady && readyIn(r)
	}
}

// decideUntil records the API's outcome for the release's revision and runs the reconciler
// until the revision is no longer the candidate.
func decideUntil(t *testing.T, o *sequenceOperator, outcome loopruntimev1.CandidateOutcomeValue) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(time.Minute)
	for {
		release := &loopruntimev1.EnvironmentRelease{}
		if err := o.reader.Get(ctx, client.ObjectKey{Namespace: o.ns, Name: releaseName}, release); err != nil {
			t.Fatal(err)
		}
		err := o.decide(ctx, release, outcome)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("record the outcome %s of revision %d: %v", outcome, release.Spec.Revision, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// retiredBy runs the operator's passes until OwnershipRoot root is gone from ns: the cell's own
// retirement of an instance no revision uses (#1719).
func retiredBy(t *testing.T, o *sequenceOperator, ns, root string, within time.Duration) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(within)
	for {
		res, err := o.rec.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: o.ns, Name: releaseName}})
		if err != nil {
			t.Logf("reconcile: %v", err)
		}
		_, getErr := adminDyn.Resource(ownershipRoots).Namespace(ns).Get(ctx, root, metav1.GetOptions{})
		if apierrors.IsNotFound(getErr) {
			return
		}
		if time.Now().After(deadline) {
			rec, recErr := o.rs.Get(ctx, o.env)
			release := &loopruntimev1.EnvironmentRelease{}
			relErr := o.reader.Get(ctx, client.ObjectKey{Namespace: o.ns, Name: releaseName}, release)
			t.Fatalf("root %s is still in %s after %s (%v); the last pass asked again after %s; roots record %+v (%v); release conditions %+v (%v)",
				root, ns, within, getErr, res.RequeueAfter, rec, recErr, release.Status.Conditions, relErr)
		}
		wait := res.RequeueAfter
		if wait == 0 || err != nil {
			wait = 500 * time.Millisecond
		}
		time.Sleep(wait)
	}
}

// askRevision sends GET / for host to address over TLS, with the instance header when
// instance is not empty, and returns the status and the revision the answering instance names.
func askRevision(address, host, instance string) (int, string, error) {
	cfg := &tls.Config{ServerName: host, InsecureSkipVerify: true} //nolint:gosec // the routers' default certificate in kind
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true}}
	req, err := http.NewRequest(http.MethodGet, "https://"+address+"/", nil)
	if err != nil {
		return 0, "", err
	}
	req.Host = host
	if instance != "" {
		req.Header.Set(previewInstanceHeader, instance)
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, resp.Header.Get(celldelivery.RevisionHeader), nil
}

// everyRouterAnswers waits until every router pod answers host on port, with the instance
// header when instance is not empty, from revision.
func everyRouterAnswers(t *testing.T, pods []corev1.Pod, port, host, instance string, revision int64) {
	t.Helper()
	want := strconv.FormatInt(revision, 10)
	for _, pod := range pods {
		untilRouter(t, pod, fmt.Sprintf("router pod %s on port %s for instance %q", pod.Name, port, instance), func() error {
			address, stop := forwardOnce(t, pod, port)
			defer stop()
			code, got, err := askRevision(address, host, instance)
			if err != nil || code != http.StatusOK || got != want {
				return fmt.Errorf("%d from revision %q (%v), want 200 from revision %s", code, got, err, want)
			}
			return nil
		})
	}
}

// controlledBy says whether an object has a controller reference to OwnershipRoot root.
func controlledBy(o *unstructured.Unstructured, root string) bool {
	for _, ref := range o.GetOwnerReferences() {
		if ref.Controller != nil && *ref.Controller && ref.Kind == "OwnershipRoot" && ref.Name == root {
			return true
		}
	}
	return false
}

// previewRoutesTo lists the IngressRoutes of ns on the preview entry point alone that lead to
// one of services, as "<IngressRoute> -> <Service>".
func previewRoutesTo(t *testing.T, ns string, services []string) []string {
	t.Helper()
	list, err := adminDyn.Resource(ingressRoutes).Namespace(ns).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, item := range list.Items {
		entryPoints, _, _ := unstructured.NestedStringSlice(item.Object, "spec", "entryPoints")
		if !previewIsTheOnlyEntryPoint(entryPoints) {
			continue
		}
		routeList, _, _ := unstructured.NestedSlice(item.Object, "spec", "routes")
		for _, r := range routeList {
			svcs, _, _ := unstructured.NestedSlice(r.(map[string]any), "services")
			for _, s := range svcs {
				if name, _ := s.(map[string]any)["name"].(string); slices.Contains(services, name) {
					found = append(found, item.GetName()+" -> "+name)
				}
			}
		}
	}
	return found
}

func TestASecondRevisionOfAServerIsProvenThroughItsPreviewTwinBeforeTheRouteMoves(t *testing.T) {
	ctx := context.Background()
	const prefix = "preview-switch"
	host := prefix + "-" + runID + ".apps.kind.test"
	prober := switchProber(t)
	e, o := deliverForHealthAt(t, prefix, host, switchRouterProver(prober))
	bindPreview(o, prober)
	pods := runningRouters(t)

	// Revision 1, the first deploy: proven on the stable route, activated by the API.
	reconcileUntil(t, o, 3*time.Minute, readyAt(1))
	decideUntil(t, o, loopruntimev1.CandidateSucceeded)
	everyRouterAnswers(t, pods, "8443", host, "", 1)
	first := deploymentRoots(t, e.ns)
	if len(first) != 1 {
		t.Fatalf("the Deployments of %s have roots %v, want revision 1's alone", e.ns, first)
	}
	firstRoot := first[0]
	services, err := kube(t).CoreV1().Services(e.ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var retiring []string
	for _, s := range services.Items {
		u, err := toUnstructured(&s)
		if err != nil {
			t.Fatal(err)
		}
		if controlledBy(u, firstRoot) {
			retiring = append(retiring, s.Name)
		}
	}
	if len(retiring) == 0 {
		t.Fatalf("root %s controls no Service in %s", firstRoot, e.ns)
	}

	// Revision 2 with a new workload. Before the API's outcome, it is proven through its twin
	// on the preview entry point, and the stable route still leads to revision 1.
	writeRevision(t, e.ns, 2, secondRevisionSnapshot(t, e.ns, e.params.Image, host))
	waiting := reconcileUntil(t, o, 3*time.Minute, func(r *loopruntimev1.EnvironmentRelease) bool {
		c, ok := componentAt(r, 2)
		return ok && (c.Reason == string(health.ReasonRouteNotProven) || c.State == loopruntimev1.ComponentReady)
	})
	t.Logf("revision 2 before its proof: %+v", waiting.Status.Components)
	release := reconcileUntil(t, o, 3*time.Minute, readyAt(2))
	if release.Status.CandidateOutcome != nil && release.Status.CandidateOutcome.Revision == 2 {
		t.Fatalf("revision 2 has an outcome before the test gave it one: %+v", release.Status.CandidateOutcome)
	}
	var candidate string
	for _, root := range deploymentRoots(t, e.ns) {
		if root != firstRoot {
			candidate = root
		}
	}
	if candidate == "" {
		t.Fatalf("no Deployment of %s runs an instance other than revision 1's %s", e.ns, firstRoot)
	}
	id := celldelivery.InstanceID(candidate)
	// The twin is named after the stable route as the cell holds it, under its routes root's
	// instance name, not after the snapshot's name.
	stable := stableRoute(t, e.ns)
	twin, err := adminDyn.Resource(ingressRoutes).Namespace(e.ns).Get(ctx, previewTwinName(stable, id), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the twin of route %s for instance %s: %v; release confirmed %d candidate %d; the IngressRoutes of %s: %s",
			stable, id, err, release.Status.ConfirmedRevision, release.Status.CandidateRevision, e.ns, describeRoutes(t, e.ns))
	}
	if entryPoints, _, _ := unstructured.NestedStringSlice(twin.Object, "spec", "entryPoints"); !previewIsTheOnlyEntryPoint(entryPoints) {
		t.Errorf("twin %s is on entry points %v, want the preview entry point alone", twin.GetName(), entryPoints)
	}
	if !controlledBy(twin, candidate) {
		t.Errorf("twin %s owners %+v, want a controller reference to OwnershipRoot %s", twin.GetName(), twin.GetOwnerReferences(), candidate)
	}
	everyRouterAnswers(t, pods, previewRouterPort, host, id, 2)
	everyRouterAnswers(t, pods, "8443", host, "", 1)

	// The API activates revision 2; the stable route moves to it, the component is Ready
	// again once every router serves the stable route from it, and the cell retires
	// revision 1's instance.
	decideUntil(t, o, loopruntimev1.CandidateSucceeded)
	reconcileUntil(t, o, 3*time.Minute, readyAt(2))
	everyRouterAnswers(t, pods, "8443", host, "", 2)
	retiredBy(t, o, e.ns, firstRoot, 3*time.Minute)
	if stale := previewRoutesTo(t, e.ns, retiring); len(stale) > 0 {
		t.Errorf("twins on the preview entry point lead to revision 1's Services: %v", stale)
	}
}

// describeRoutes names each IngressRoute of ns with its entry points, matches, Services and
// controller, for a failure to say what the operator applied instead of the twin.
func describeRoutes(t *testing.T, ns string) string {
	t.Helper()
	list, err := adminDyn.Resource(ingressRoutes).Namespace(ns).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return err.Error()
	}
	var out []string
	for _, r := range list.Items {
		eps, _, _ := unstructured.NestedStringSlice(r.Object, "spec", "entryPoints")
		routes, _, _ := unstructured.NestedSlice(r.Object, "spec", "routes")
		var matches []string
		for _, x := range routes {
			route, _ := x.(map[string]any)
			m, _ := route["match"].(string)
			services, _, _ := unstructured.NestedSlice(route, "services")
			for _, sv := range services {
				svc, _ := sv.(map[string]any)
				m += fmt.Sprintf(" -> %v", svc["name"])
			}
			matches = append(matches, m)
		}
		controller := ""
		if c := metav1.GetControllerOf(&r); c != nil {
			controller = c.Name
		}
		out = append(out, fmt.Sprintf("%s %v %v controller %s", r.GetName(), eps, matches, controller))
	}
	return strings.Join(out, "; ")
}

// stableRoute is the name of the one IngressRoute of ns on the public entry point: the
// snapshot's route under its routes root's instance name.
func stableRoute(t *testing.T, ns string) string {
	t.Helper()
	list, err := adminDyn.Resource(ingressRoutes).Namespace(ns).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range list.Items {
		if eps, _, _ := unstructured.NestedStringSlice(r.Object, "spec", "entryPoints"); slices.Equal(eps, []string{"websecure"}) {
			names = append(names, r.GetName())
		}
	}
	if len(names) != 1 {
		t.Fatalf("the IngressRoutes of %s on websecure are %v, want the stable route alone; all of them: %s", ns, names, describeRoutes(t, ns))
	}
	return names[0]
}
