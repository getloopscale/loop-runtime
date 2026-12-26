// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseprop"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// The release sequence property (phase 4 of the operator design): after every release of a
// sequence settles, every object of the environment's namespace hangs, by owner UID, from a
// root of the release that serves, derived objects of the cell's controllers included (the
// ReplicaSets and Pods of the Deployments, the HPAs of the ScaledObjects, the EndpointSlices
// and Endpoints of the Services); everything the release that serves runs is there; and no
// object that is not the environment's was written, deleted or adopted, as the API server
// shows them and as the operator's own writes show (releaseprop.Check).
//
// The operator is sequenceOperator: the production releaseapply.Reconciler and Applier up to a
// revision applied or stalled and its confirmation or abandonment on the outcome the release
// records, and lifecycleStandIn for the retirement of its roots, which no production code does
// yet. The phase 4 criterion is met once lifecycleStandIn gives way to it.

// propertySequences is how many sequences TestRandomReleaseSequences runs in CI, from seed
// firstSeed on. A longer run sets releaseprop.SequencesEnv and releaseprop.FirstSeedEnv (the
// nightly and dispatched runs of operator-apply-kind.yml); one sequence replays with
// releaseprop.SeedEnv.
const (
	propertySequences = 2
	firstSeed         = 1
)

var sequenceConfig = releaseprop.Config{Releases: 5, MaxComponents: 3, MaxFaults: 2}

var environmentReleases = schema.GroupVersionResource{Group: loopruntimev1.GroupVersion.Group, Version: loopruntimev1.GroupVersion.Version, Resource: "environmentreleases"}

// sequenceEnv is one environment of the cell and its EnvironmentRelease, which the test writes
// as the delivery agent would.
type sequenceEnv struct {
	env, ns  string
	identity loopruntimev1.EnvironmentIdentity
	release  types.UID
	params   releaseprop.Params
}

func newUUID(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// newSequenceEnv opens an environment of the cell: its namespace, held; its barrier and roots
// records; and its EnvironmentRelease, at no revision yet.
func newSequenceEnv(t *testing.T, prefix string) *sequenceEnv {
	t.Helper()
	ctx := context.Background()
	e := &sequenceEnv{identity: loopruntimev1.EnvironmentIdentity{TenantID: "tn-" + newUUID(t), ProjectID: newUUID(t), EnvironmentUID: newUUID(t)}}
	// The operator keeps an environment's records under its UID (releaseapply.Environment).
	e.env = e.identity.EnvironmentUID
	runEnvironments.Store(e.env, true)
	var err error
	if e.ns, err = namespace(ctx, prefix, e.env); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = admin.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: e.ns}})
	})
	// The cell's registration of the environment, which the operator reads its namespaces from.
	reg := &loopruntimev1.EnvironmentRegistration{
		ObjectMeta: metav1.ObjectMeta{Namespace: platformNamespace, Name: e.ns},
		Spec: loopruntimev1.EnvironmentRegistrationSpec{
			Identity: e.identity, CellID: "kindtest", Epoch: 1,
			Namespaces:       []loopruntimev1.AuthorizedNamespace{{Name: e.ns, UID: "kindtest-" + e.ns, Role: loopruntimev1.NamespaceRoleApp}},
			ExecutionProfile: loopruntimev1.ExecutionProfile{ServiceAccountName: "loop-runtime-app", PriorityClassName: "tenant-standard"},
			Limits: loopruntimev1.EnvironmentLimits{MaxReplicas: 3, ContainerCPU: resource.MustParse("1"),
				ContainerMemory: resource.MustParse("1Gi"), ContainerEphemeralStorage: resource.MustParse("1Gi")},
		},
	}
	if err := admin.Create(ctx, reg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), reg) })
	if err := writes().Open(ctx, e.env, 1, e.ns); err != nil {
		t.Fatal(err)
	}
	if err := (&roots.Store{Writes: writes()}).Open(ctx, e.env, e.ns); err != nil {
		t.Fatal(err)
	}
	e.params = releaseprop.Params{Namespace: e.ns, Image: backendImage(t), Start: time.Now()}
	return e
}

// releaseName is the name of the environment's EnvironmentRelease.
const releaseName = "release"

// write sets the EnvironmentRelease to revision r, as the delivery agent writes it, creating it
// at the first revision, and returns the snapshot as the cell parses it.
func (e *sequenceEnv) write(t *testing.T, r releaseprop.Release) celldelivery.Snapshot {
	t.Helper()
	raw, err := releaseprop.Snapshot(e.params, r)
	if err != nil {
		t.Fatal(err)
	}
	s, err := celldelivery.ParseSnapshot(raw)
	if err != nil {
		t.Fatal(err)
	}
	e.writeSnapshot(t, r.Revision, raw)
	return s
}

// writeSnapshot sets the EnvironmentRelease to revision rev with the snapshot raw, as the
// delivery agent writes it, creating it at the first revision.
func (e *sequenceEnv) writeSnapshot(t *testing.T, rev int64, raw []byte) {
	t.Helper()
	ctx := context.Background()
	releases := adminDyn.Resource(environmentReleases).Namespace(e.ns)
	spec := map[string]any{
		"identity": map[string]any{"tenantID": e.identity.TenantID, "projectID": e.identity.ProjectID, "environmentUID": e.identity.EnvironmentUID},
		"epoch":    int64(1), "revision": rev, "snapshot": raw,
	}
	if e.release == "" {
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": loopruntimev1.GroupVersion.String(), "kind": "EnvironmentRelease",
			"metadata": map[string]any{"namespace": e.ns, "name": releaseName}, "spec": spec,
		}}
		created, err := releases.Create(ctx, obj, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("the EnvironmentRelease: %v", err)
		}
		e.release = created.GetUID()
		return
	}
	for {
		live, err := releases.Get(ctx, releaseName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		live.Object["spec"] = spec
		if _, err = releases.Update(ctx, live, metav1.UpdateOptions{}); err == nil {
			return
		}
		if !apierrors.IsConflict(err) {
			t.Fatalf("revision %d of the EnvironmentRelease: %v", rev, err)
		}
	}
}

// effectLog keeps the effects the operators of one release record.
type effectLog struct {
	mu      sync.Mutex
	effects []releaseapply.Effect
}

func (l *effectLog) Record(e releaseapply.Effect) {
	l.mu.Lock()
	l.effects = append(l.effects, e)
	l.mu.Unlock()
}

func (l *effectLog) all() []releaseapply.Effect {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.effects)
}

// operatorConfig is the config of one operator process of a release, stacked as the operator
// stacks it: the fault injector next to the connection, the effect log over it, the barrier's
// Audit-IDs on top. It writes as this run's operator, with the production roles only.
func operatorConfig(t *testing.T, in *releaseprop.Injector, log releaseapply.EffectLog) *rest.Config {
	t.Helper()
	base := rest.CopyConfig(adminCfg)
	base.WrapTransport, base.Transport = nil, nil
	base.Impersonate = rest.ImpersonationConfig{UserName: operatorName, Groups: []string{"system:authenticated"}}
	base.Timeout = 60 * time.Second
	cfg, err := in.Operator(base)
	if err != nil {
		t.Fatal(err)
	}
	if err := releaseapply.RecordEffects(cfg, log); err != nil {
		t.Fatal(err)
	}
	barrier.SendAuditIDs(cfg)
	return cfg
}

// deliver applies release r with its faults until the environment settles on it, starting a
// new operator after each crash, and returns the effects the operators recorded. Every fault
// of the release must have fired, and every answer the injector took away must be an
// indeterminate effect of the log.
func (e *sequenceEnv) deliver(t *testing.T, what string, r releaseprop.Release) []releaseapply.Effect {
	t.Helper()
	e.write(t, r)
	ctx := context.Background()
	in := releaseprop.NewInjector(r.Faults)
	log := &effectLog{}
	operator := func() *sequenceOperator {
		d, err := newSequenceOperator(operatorConfig(t, in, log), e.env, e.ns)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := operator()
	const maxSteps = 2000
	// A release of this size settles in seconds (seed 1 of the first CI run: five releases in
	// 43 s); one that has not in 90 s is waiting on something that will not come.
	start := time.Now()
	deadline := start.Add(90 * time.Second)
	var last error
	for step := 0; ; step++ {
		if step == maxSteps || time.Now().After(deadline) {
			t.Fatalf("%s\nrelease %d did not settle after %d steps; the last error: %v\nthe writes of the release:\n%s", what, r.Revision, step, last, trace(in, log.all()))
		}
		settled, err := d.step(ctx, r.Revision)
		if settled {
			// The settle time of every release, read from the CI log to size the deadline.
			t.Logf("releaseprop: release %d settled in %s after %d steps", r.Revision, time.Since(start).Round(time.Millisecond), step+1)
			break
		}
		switch {
		case errors.Is(err, releaseprop.ErrCrashed):
			d = operator()
		case definitive(err):
			t.Fatalf("%s\nrelease %d, step %d: no later step can get past this: %v\nthe writes of the release:\n%s", what, r.Revision, step, err, trace(in, log.all()))
		case err != nil:
			last = err
			time.Sleep(100 * time.Millisecond)
		}
	}
	if c := e.stall(t); c != nil && !r.Fails() {
		t.Fatalf("%s\nrelease %d stalled with %s, and the sequence expects it to run: %s\nthe writes of the release:\n%s", what, r.Revision, c.Reason, c.Message, trace(in, log.all()))
	}
	if fired := in.Fired(); !slices.Equal(fired, r.Faults) {
		t.Fatalf("%s\nrelease %d fired faults %v of %v: the bound on its writes is wrong (it sent %d)", what, r.Revision, fired, r.Faults, in.Writes())
	}
	// One indeterminate effect for each lost answer, each effect matched once: two lost answers
	// of writes outside any attempt share the empty ID, and one effect must not stand for both.
	effects := log.all()
	used := make([]bool, len(effects))
	for _, id := range in.Lost() {
		i := slices.IndexFunc(effects, func(ef releaseapply.Effect) bool {
			return ef.AuditID == id && ef.Outcome == releaseapply.OutcomeIndeterminate
		})
		for i >= 0 && used[i] {
			next := slices.IndexFunc(effects[i+1:], func(ef releaseapply.Effect) bool {
				return ef.AuditID == id && ef.Outcome == releaseapply.OutcomeIndeterminate
			})
			if next < 0 {
				i = -1
			} else {
				i += 1 + next
			}
		}
		if i < 0 {
			t.Fatalf("%s\nrelease %d: the answer to %q was lost, and the effect log holds no indeterminate effect of it left unmatched\nthe writes of the release:\n%s", what, r.Revision, id, trace(in, effects))
		}
		used[i] = true
	}
	return effects
}

// trace lists the writes of a release as the injector counted them, then the effects the
// operator's log recorded of them.
func trace(in *releaseprop.Injector, effects []releaseapply.Effect) string {
	var b strings.Builder
	for _, line := range in.Trace() {
		fmt.Fprintf(&b, "  %s\n", line)
	}
	b.WriteString("the effects:\n")
	for _, e := range effects {
		fmt.Fprintf(&b, "  %s %s %s/%s root=%q attempt=%s audit=%s: %s %d\n", e.Verb, e.Resource.GroupResource(), e.Namespace, e.Name, e.Root, e.Attempt, e.AuditID, e.Outcome, e.Code)
	}
	return b.String()
}

// definitive is an error no later step of the operator can change: the API server's roles or
// schema refused the write (an invalid object of the snapshot is the effects' to stall on, so
// one that reaches here was not handled). Only what can converge (a conflict, a write whose
// answer is unknown, an open attempt, the garbage collector) is retried.
func definitive(err error) bool {
	return apierrors.IsForbidden(err) || apierrors.IsInvalid(err)
}

// stall is the Stalled condition of the release's current generation, if the effects set one.
func (e *sequenceEnv) stall(t *testing.T) *metav1.Condition {
	t.Helper()
	release := &loopruntimev1.EnvironmentRelease{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: e.ns, Name: releaseName}, release); err != nil {
		t.Fatal(err)
	}
	return stalled(release)
}

// rootsOf reads the environment's roots.
func (e *sequenceEnv) rootsOf(t *testing.T) roots.Record {
	t.Helper()
	r, err := (&roots.Store{Writes: writes()}).Get(context.Background(), e.env)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// aggregated are the API groups that serve no stored object: their listings are computed.
var aggregated = []string{"metrics.k8s.io", "custom.metrics.k8s.io", "external.metrics.k8s.io"}

// listCell lists every object of namespaces, every listable namespaced resource of the cell,
// each page to the end, as the administrator.
func listCell(t *testing.T, namespaces ...string) []releaseprop.Object {
	t.Helper()
	ctx := context.Background()
	disco, err := discovery.NewDiscoveryClientForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	lists, err := disco.ServerPreferredNamespacedResources()
	if err != nil {
		var failed *discovery.ErrGroupDiscoveryFailed
		if !errors.As(err, &failed) {
			t.Fatalf("discovery: %v", err)
		}
		for gv := range failed.Groups {
			if !slices.Contains(aggregated, gv.Group) {
				t.Fatalf("discovery of %s failed, so the listing would be incomplete: %v", gv, err)
			}
		}
	}
	var out []releaseprop.Object
	for _, l := range lists {
		gv, err := schema.ParseGroupVersion(l.GroupVersion)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(aggregated, gv.Group) {
			continue
		}
		for _, res := range l.APIResources {
			if strings.Contains(res.Name, "/") || !slices.Contains(res.Verbs, "list") {
				continue
			}
			gvr := gv.WithResource(res.Name)
			for _, ns := range namespaces {
				cont := ""
				for {
					page, err := adminDyn.Resource(gvr).Namespace(ns).List(ctx, metav1.ListOptions{Limit: 250, Continue: cont})
					if err != nil {
						t.Fatalf("list %s in %s: %v", gvr, ns, err)
					}
					for _, o := range page.Items {
						out = append(out, releaseprop.Object{
							GVR: gvr, Namespace: o.GetNamespace(), Name: o.GetName(), UID: o.GetUID(),
							ResourceVersion: o.GetResourceVersion(), Generation: o.GetGeneration(),
							Owners: o.GetOwnerReferences(), Deleting: o.GetDeletionTimestamp() != nil,
							Labels: o.GetLabels(), Annotations: o.GetAnnotations(), Finalizers: o.GetFinalizers(),
						})
					}
					if cont = page.GetContinue(); cont == "" {
						break
					}
				}
			}
		}
	}
	return out
}

// exempt says why an object of an environment's namespace has no owner by design.
func exempt(o releaseprop.Object) string {
	switch {
	case o.GVR.Group == "" && o.GVR.Resource == "configmaps" && o.Name == "kube-root-ca.crt":
		return "the namespace's CA bundle, which the root CA publisher writes"
	case o.GVR.Group == "" && o.GVR.Resource == "serviceaccounts" && o.Name == "default":
		return "the namespace's default ServiceAccount"
	case o.GVR.Group == "rbac.authorization.k8s.io" && o.GVR.Resource == "rolebindings" && o.Name == barrier.HoldName:
		return "the operator's hold of the namespace"
	case o.GVR.Resource == "events" && (o.GVR.Group == "" || o.GVR.Group == "events.k8s.io"):
		return "events expire on their own and name no owner"
	case o.GVR == environmentReleases && o.Name == releaseName:
		return "the release itself, which the delivery agent writes"
	case o.GVR.Group == loopruntimev1.GroupVersion.Group && o.GVR.Resource == "releasesnapshots" && slices.Contains(loopruntimev1.ReleaseSnapshotSlots, o.Name):
		// A slot outlives every root: it keeps the copy of the confirmed revision that a root's
		// retirement must not take away, so it hangs from no root, like the release.
		return "the cell's copy of a revision's snapshot, one of the environment's two slots"
	}
	return ""
}

// statusWritten are the resources whose controllers move an object's resourceVersion with no
// write of the operator.
var statusWritten = map[schema.GroupResource]bool{
	{Group: "apps", Resource: "deployments"}:                                   true,
	{Group: "apps", Resource: "replicasets"}:                                   true,
	{Resource: "pods"}:                                                         true,
	{Resource: "endpoints"}:                                                    true,
	{Group: "discovery.k8s.io", Resource: "endpointslices"}:                    true,
	{Group: "keda.sh", Resource: "scaledobjects"}:                              true,
	{Group: "autoscaling", Resource: "horizontalpodautoscalers"}:               true,
	{Group: "policy", Resource: "poddisruptionbudgets"}:                        true,
	{Group: loopruntimev1.GroupVersion.Group, Resource: "environmentreleases"}: true,
}

// controllerMetadata are the labels, annotations and finalizers the cell's controllers put on
// an object of a StatusWritten resource on their own: the Deployment controller numbers the
// revisions, KEDA marks and holds its ScaledObjects.
//
// Each from the source of the version the cell runs: the Deployment controller's
// RevisionAnnotation (kubernetes v1.34.11 and v1.37.4,
// pkg/controller/deployment/util/deployment_util.go:48 and :179), KEDA's finalizer and owner
// label (keda v2.21.2, controllers/keda/scaledobject_finalizer.go:35 and
// controllers/keda/scaledobject_controller.go:342-355).
func controllerMetadata(gr schema.GroupResource, field releaseprop.MetadataField, key string) bool {
	switch gr {
	case schema.GroupResource{Group: "apps", Resource: "deployments"}:
		return field == releaseprop.FieldAnnotation && key == "deployment.kubernetes.io/revision"
	case schema.GroupResource{Group: "keda.sh", Resource: "scaledobjects"}:
		return field == releaseprop.FieldFinalizer && key == "finalizer.keda.sh" ||
			field == releaseprop.FieldLabel && key == "scaledobject.keda.sh/name"
	}
	return false
}

// foreignFixtures are the objects of a sequence that are not its environment's.
type foreignFixtures struct {
	namespaces []string
	objects    []releaseprop.Object
}

// seedForeign makes the objects that are not e's: another environment, applied once by the
// same operator; a third party's ConfigMap, without labels, in e's namespace, a PodDisruptionBudget
// under the name of one of e's objects in a namespace of no environment; and, when the
// sequence says so, a third party's PodDisruptionBudget in e's namespace under the name the
// PodDisruptionBudget of seq.Taken would have. It returns them as listed.
func seedForeign(t *testing.T, prefix string, e *sequenceEnv, seq releaseprop.Sequence) foreignFixtures {
	t.Helper()
	ctx := context.Background()
	other := newSequenceEnv(t, prefix+"-b")
	theirs := releaseprop.Release{Revision: 1, Components: []releaseprop.Component{
		{Name: "api", Template: "a", Scale: releaseprop.ScaleFixedOne}, {Name: "web", Template: "a", Scale: releaseprop.ScaleCPU}}}
	other.deliver(t, "the other environment", theirs)
	plain, err := unheldNamespace(ctx, prefix+"-plain", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = admin.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: plain}})
	})
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: e.ns, Name: "third-party"}, Data: map[string]string{"owner": "a third party"}}
	if err := admin.Create(ctx, cm); err != nil {
		t.Fatalf("the third party's ConfigMap: %v", err)
	}
	thirdParty := func(ns, name string) {
		one := intstr.FromInt32(1)
		// Only a field the component's own budget sets to the same value: an apply over it would
		// share the field instead of conflicting, and take the object over.
		pdb := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec: policyv1.PodDisruptionBudgetSpec{MaxUnavailable: &one}}
		if err := admin.Create(ctx, pdb); err != nil {
			t.Fatalf("the third party's PodDisruptionBudget %s/%s: %v", ns, name, err)
		}
	}
	thirdParty(plain, releaseprop.BudgetName(seq.Releases[0].Components[0]))
	if seq.Taken != nil {
		thirdParty(e.ns, releaseprop.BudgetName(*seq.Taken))
	}
	// Of the other environment, what its operator wrote (its roots and their objects) and its
	// records: the objects the cell's controllers derive come and go on their own.
	f := foreignFixtures{namespaces: []string{other.ns, plain}}
	written := map[releaseprop.Ref]bool{}
	for _, c := range theirs.Components {
		for _, o := range releaseprop.Objects(other.params, c) {
			written[releaseprop.Ref{GR: schemaGR(o), Namespace: other.ns, Name: o.GetName()}] = true
		}
	}
	for _, o := range listCell(t, other.ns, plain, e.ns, platformNamespace) {
		switch {
		case o.Namespace == platformNamespace && o.GVR.Resource == "configmaps" && o.Name == barrier.Name(other.env),
			o.Namespace == other.ns && (written[o.Ref()] || o.GVR == ownershipRoots || o.GVR.Resource == "environmentreleases" && o.Name == releaseName ||
				o.GVR.Resource == "rolebindings" && o.Name == barrier.HoldName),
			o.Namespace == plain && o.GVR.Resource == "poddisruptionbudgets",
			o.Namespace == e.ns && o.GVR.Resource == "configmaps" && o.Name != "kube-root-ca.crt",
			o.Namespace == e.ns && o.GVR.Resource == "poddisruptionbudgets":
			f.objects = append(f.objects, o)
		}
	}
	// Each component's root and objects, the other environment's record, release and hold, the
	// two third parties' objects.
	want := len(theirs.Components)*(1+releaseprop.ObjectsPerComponent) + 5
	if seq.Taken != nil {
		want++
	}
	if len(f.objects) != want {
		t.Fatalf("%d foreign objects listed, want %d: %v", len(f.objects), want, f.objects)
	}
	return f
}

func schemaGR(o *unstructured.Unstructured) schema.GroupResource {
	gvk := o.GroupVersionKind()
	resource := strings.ToLower(gvk.Kind) + "s"
	return schema.GroupResource{Group: gvk.Group, Resource: resource}
}

// judge checks the cell once release i of what settled: the release that serves is expected,
// as both the roots' record and the listing show.
func (e *sequenceEnv) judge(t *testing.T, what string, i int, confirmed int64, expected []releaseprop.Component, f foreignFixtures, effects []releaseapply.Effect) {
	t.Helper()
	r := e.rootsOf(t)
	active, all := activeRoots(r)
	var served []releaseprop.Served
	for _, c := range expected {
		name := r.Snapshots[r.Confirmed][c.Name]
		root := r.Roots[name].UID
		served = append(served, releaseprop.Served{Ref: releaseprop.Ref{GR: ownershipRoots.GroupResource(), Namespace: e.ns, Name: name}, Root: root})
		for _, o := range releaseprop.Objects(e.params, c) {
			served = append(served, releaseprop.Served{Ref: releaseprop.Ref{GR: schemaGR(o), Namespace: e.ns, Name: o.GetName()}, Root: root})
		}
	}
	exp := releaseprop.Expectation{
		Namespaces: []string{e.ns}, Active: active, Roots: all, Served: served, Foreign: f.objects,
		StatusWritten: statusWritten, ControllerMetadata: controllerMetadata, Exempt: exempt,
		Writable: func(ef releaseapply.Effect) bool {
			return ef.Namespace == e.ns || ef.Namespace == platformNamespace && ef.Resource.Resource == "configmaps" && ef.Name == barrier.Name(e.env)
		},
	}
	objs := listCell(t, append([]string{e.ns, platformNamespace}, f.namespaces...)...)
	if v := releaseprop.Check(objs, exp, effects); len(v) > 0 {
		lines := make([]string, 0, len(v))
		for _, x := range v {
			lines = append(lines, "  "+x.String())
		}
		// The first line names the first violation: it is what a mutant's red log shows.
		t.Fatalf("after release %d, %s\n%s\nevery violation:\n%s", i+1, strings.TrimSpace(lines[0]), what, strings.Join(lines, "\n"))
	}
	// After the oracle, so a release that adopts what it must refuse fails as an adoption.
	if r.Confirmed != confirmed {
		t.Fatalf("%s\nafter release %d the confirmed revision is %d, want %d", what, i+1, r.Confirmed, confirmed)
	}
	want := map[string]string{}
	for _, c := range expected {
		want[c.Name] = c.Digest()
	}
	if got := confirmedComponents(r); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%s\nafter release %d the confirmed revision %d runs %v, want %v", what, i+1, r.Confirmed, got, want)
	}
}

// runSequence delivers every release of seq to a new environment and judges the cell after
// each.
func runSequence(t *testing.T, prefix string, seq releaseprop.Sequence) {
	runSequenceOn(t, newSequenceEnv(t, prefix), prefix, seq)
}

func seeds(t *testing.T) []uint64 {
	t.Helper()
	if v := os.Getenv(releaseprop.SeedEnv); v != "" {
		s, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatalf("%s=%q: %v", releaseprop.SeedEnv, v, err)
		}
		return []uint64{s}
	}
	n, first := uint64(propertySequences), uint64(firstSeed)
	for env, p := range map[string]*uint64{releaseprop.SequencesEnv: &n, releaseprop.FirstSeedEnv: &first} {
		if v := os.Getenv(env); v != "" {
			x, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				t.Fatalf("%s=%q: %v", env, v, err)
			}
			*p = x
		}
	}
	out := make([]uint64, 0, n)
	for s := first; s < first+n; s++ {
		out = append(out, s)
	}
	return out
}

func TestRandomReleaseSequencesLeaveNoOrphanAndTouchNoForeignObject(t *testing.T) {
	for _, seed := range seeds(t) {
		seq := releaseprop.Generate(seed, sequenceConfig)
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			start := time.Now()
			runSequence(t, fmt.Sprintf("seq%d", seed), seq)
			t.Logf("%s\nsettled and judged in %s", seq, time.Since(start).Round(time.Second))
		})
	}
}

// A release succeeds, the next two fail (an invalid object, then a name a third party holds),
// and the fourth succeeds: the environment ends on the fourth, with nothing of the second or
// the third left and the third party's object untouched. The component the first and the
// fourth share keeps the first one's root through both failures.
func TestOkFailFailOkEndsOnTheFourthRelease(t *testing.T) {
	jobs := releaseprop.Component{Name: "jobs", Template: "a", Scale: releaseprop.ScaleFixedOne}
	collides := releaseprop.Component{Name: "web", Template: "b", Scale: releaseprop.ScaleFixedTwo}
	seq := releaseprop.Sequence{Seed: 0, Taken: &collides, Releases: []releaseprop.Release{
		{Revision: 1, Components: []releaseprop.Component{
			{Name: "api", Template: "a", Scale: releaseprop.ScaleCPU}, jobs, {Name: "web", Template: "a", Scale: releaseprop.ScaleFixedOne}}},
		{Revision: 2, Components: []releaseprop.Component{
			{Name: "api", Template: "a", Scale: releaseprop.ScaleCPU}, jobs, {Name: "web", Template: "b", Scale: releaseprop.ScaleFixedOne},
			{Name: "web-v2", Template: "b", Scale: releaseprop.ScaleEvent, Invalid: true}}},
		{Revision: 3, Components: []releaseprop.Component{{Name: "api", Template: "b", Scale: releaseprop.ScaleEvent}, jobs, collides}},
		{Revision: 4, Components: []releaseprop.Component{{Name: "api", Template: "b", Scale: releaseprop.ScaleEvent}, jobs, {Name: "web", Template: "b", Scale: releaseprop.ScaleFixedOne}}},
	}}
	for i := range seq.Releases {
		seq.Releases[i].Taken = collides.Digest()
	}
	if f := []bool{seq.Releases[0].Fails(), seq.Releases[1].Fails(), seq.Releases[2].Fails(), seq.Releases[3].Fails()}; !slices.Equal(f, []bool{false, true, true, false}) {
		t.Fatalf("the sequence fails as %v, not ok, fail, fail, ok", f)
	}
	e := newSequenceEnv(t, "okfailfailok")
	runSequenceOn(t, e, "okfailfailok", seq)

	r := e.rootsOf(t)
	if r.Confirmed != 4 || r.Candidate != 0 {
		t.Fatalf("the environment ends on revision %d with candidate %d, not on the fourth", r.Confirmed, r.Candidate)
	}
	for name, root := range r.Roots {
		inFourth := slices.Contains(mapValues(r.Snapshots[4]), name)
		switch {
		case inFourth && root.State != roots.StateRetained:
			t.Errorf("root %s of the fourth release is %s", name, root.State)
		case !inFourth && root.State != roots.StateGone:
			t.Errorf("root %s of revision %d is %s, not Gone", name, root.Revision, root.State)
		}
	}
	if got := r.Snapshots[4]["jobs"]; got != r.Snapshots[1]["jobs"] {
		t.Errorf("the fourth release runs jobs from root %s, not from the first release's %s", got, r.Snapshots[1]["jobs"])
	}
	// Nothing of the failed releases is left under any name.
	live := map[releaseprop.Ref]bool{}
	for _, o := range listCell(t, e.ns) {
		live[o.Ref()] = true
	}
	for _, rel := range seq.Releases[1:3] {
		for _, c := range rel.Components {
			if slices.ContainsFunc(seq.Releases[3].Components, func(x releaseprop.Component) bool { return x.Digest() == c.Digest() }) {
				continue
			}
			for _, o := range releaseprop.Objects(e.params, c) {
				ref := releaseprop.Ref{GR: schemaGR(o), Namespace: e.ns, Name: o.GetName()}
				if live[ref] && !(c.Digest() == collides.Digest() && o.GetName() == releaseprop.BudgetName(collides)) {
					t.Errorf("%s of failed revision %d is still there", ref, rel.Revision)
				}
			}
		}
	}
}

// runSequenceOn is runSequence on an environment already open, whose fixtures take prefix.
func runSequenceOn(t *testing.T, e *sequenceEnv, prefix string, seq releaseprop.Sequence) {
	f := seedForeign(t, prefix, e, seq)
	what := seq.String()
	expected := releaseprop.Expected(seq)
	var effects []releaseapply.Effect
	var confirmed int64
	for i, r := range seq.Releases {
		effects = append(effects, e.deliver(t, what, r)...)
		// A release that does not fail is confirmed, even when it runs what the one before ran.
		if !r.Fails() {
			confirmed = r.Revision
		}
		e.judge(t, what, i, confirmed, expected[i], f, effects)
	}
}

func mapValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}
