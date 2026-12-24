// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseprop

import (
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

var (
	rootsGVR       = schema.GroupVersionResource{Group: "runtime.getloopscale.com", Version: "v1", Resource: "ownershiproots"}
	deploymentsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	replicaSetsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	podsGVR        = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	configMapsGVR  = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	servicesGVR    = schema.GroupVersionResource{Version: "v1", Resource: "services"}
	endpointsGVR   = schema.GroupVersionResource{Version: "v1", Resource: "endpoints"}
	budgetsGVR     = schema.GroupVersionResource{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets"}
)

func obj(gvr schema.GroupVersionResource, ns, name string, uid types.UID, owners ...types.UID) Object {
	o := Object{GVR: gvr, Namespace: ns, Name: name, UID: uid, ResourceVersion: "1", Generation: 1}
	for _, u := range owners {
		o.Owners = append(o.Owners, metav1.OwnerReference{UID: u, Name: string(u), Kind: "Owner"})
	}
	return o
}

// served is an environment whose release serves root "root": a Deployment, its ReplicaSet and
// Pod, a Service and its Endpoints, and the namespace's CA bundle.
func served() ([]Object, Expectation) {
	objs := []Object{
		obj(rootsGVR, "env", "web-r1", "root"),
		obj(deploymentsGVR, "env", "web", "dep", "root"),
		obj(replicaSetsGVR, "env", "web-1", "rs", "dep"),
		obj(podsGVR, "env", "web-1-a", "pod", "rs"),
		obj(servicesGVR, "env", "web", "svc", "root"),
		obj(endpointsGVR, "env", "web", "ep"),
		obj(configMapsGVR, "env", "kube-root-ca.crt", "ca"),
		obj(configMapsGVR, "other", "web", "theirs"),
	}
	exp := Expectation{
		Namespaces:    []string{"env"},
		Active:        map[types.UID]bool{"root": true},
		Roots:         map[types.UID]bool{"root": true, "old-root": true},
		Served:        []Served{{Ref: Ref{GR: deploymentsGVR.GroupResource(), Namespace: "env", Name: "web"}, Root: "root"}},
		Foreign:       []Object{obj(configMapsGVR, "other", "web", "theirs")},
		StatusWritten: map[schema.GroupResource]bool{deploymentsGVR.GroupResource(): true},
		Exempt: func(o Object) string {
			if o.Name == "kube-root-ca.crt" {
				return "the namespace's CA bundle"
			}
			return ""
		},
		Writable: func(e releaseapply.Effect) bool { return e.Namespace == "env" },
	}
	return objs, exp
}

func TestCheckPassesAServedEnvironment(t *testing.T) {
	objs, exp := served()
	if v := Check(objs, exp, []releaseapply.Effect{{Verb: "create", Resource: configMapsGVR, Namespace: "env", Name: "x", Outcome: releaseapply.OutcomeStored}}); len(v) != 0 {
		t.Fatalf("violations of a served environment: %v", v)
	}
}

func TestCheckFindsEachViolation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(objs []Object, exp *Expectation) ([]Object, []releaseapply.Effect)
		want   ViolationKind
		object string
	}{
		{"a pod of a retired root's workload", func(objs []Object, _ *Expectation) ([]Object, []releaseapply.Effect) {
			return append(objs, obj(rootsGVR, "env", "web-r0", "old-root"), obj(deploymentsGVR, "env", "old", "old-dep", "old-root"),
				obj(podsGVR, "env", "old-pod", "p2", "old-dep")), nil
		}, Orphan, "old-pod"},
		{"an owner that is gone", func(objs []Object, _ *Expectation) ([]Object, []releaseapply.Effect) {
			return append(objs, obj(replicaSetsGVR, "env", "dangling", "d", "gone")), nil
		}, Orphan, "dangling"},
		{"an owner of another namespace", func(objs []Object, _ *Expectation) ([]Object, []releaseapply.Effect) {
			return append(objs, obj(configMapsGVR, "env", "cross", "x", "theirs")), nil
		}, Orphan, "cross"},
		{"an Endpoints without its Service", func(objs []Object, _ *Expectation) ([]Object, []releaseapply.Effect) {
			return append(objs, obj(endpointsGVR, "env", "api", "ep2")), nil
		}, Orphan, "api"},
		{"an object without an owner", func(objs []Object, _ *Expectation) ([]Object, []releaseapply.Effect) {
			return append(objs, obj(configMapsGVR, "env", "loose", "l")), nil
		}, Orphan, "loose"},
		{"a served object being deleted", func(objs []Object, _ *Expectation) ([]Object, []releaseapply.Effect) {
			objs[1].Deleting = true
			return objs, nil
		}, Missing, "web"},
		{"the served workload gone", func(objs []Object, _ *Expectation) ([]Object, []releaseapply.Effect) {
			return append(objs[:1:1], objs[2:]...), nil
		}, Missing, "web"},
		{"a foreign object deleted", func(objs []Object, _ *Expectation) ([]Object, []releaseapply.Effect) {
			return objs[:len(objs)-1], nil
		}, ForeignDeleted, "theirs"},
		{"a foreign object replaced under its name", func(objs []Object, _ *Expectation) ([]Object, []releaseapply.Effect) {
			objs[len(objs)-1].UID = "ours"
			return objs, nil
		}, ForeignDeleted, "took its name"},
		{"a foreign object written", func(objs []Object, _ *Expectation) ([]Object, []releaseapply.Effect) {
			objs[len(objs)-1].ResourceVersion = "2"
			return objs, nil
		}, ForeignChanged, "theirs"},
		{"a foreign object adopted", func(objs []Object, _ *Expectation) ([]Object, []releaseapply.Effect) {
			objs[len(objs)-1].Owners = []metav1.OwnerReference{{UID: "old-root", Name: "web-r0"}}
			objs[len(objs)-1].ResourceVersion = "1"
			return objs, nil
		}, Adopted, "theirs"},
		{"a foreign workload's generation moved", func(objs []Object, exp *Expectation) ([]Object, []releaseapply.Effect) {
			theirs := obj(deploymentsGVR, "other", "api", "their-dep")
			exp.Foreign = append(exp.Foreign, theirs)
			theirs.Generation, theirs.ResourceVersion = 2, "9"
			return append(objs, theirs), nil
		}, ForeignChanged, "their-dep"},
		{"a foreign object adopted through an object of the environment", func(objs []Object, exp *Expectation) ([]Object, []releaseapply.Effect) {
			theirs := obj(budgetsGVR, "env", "their-budget", "their-pdb")
			exp.Foreign = append(exp.Foreign, theirs)
			theirs.Owners = []metav1.OwnerReference{{UID: "dep", Name: "web"}}
			exp.StatusWritten[budgetsGVR.GroupResource()] = true
			return append(objs, theirs), nil
		}, Adopted, "their-pdb"},
		{"a label put on a foreign object whose status moves", func(objs []Object, exp *Expectation) ([]Object, []releaseapply.Effect) {
			theirs := obj(deploymentsGVR, "other", "api", "their-dep")
			exp.Foreign = append(exp.Foreign, theirs)
			theirs.ResourceVersion, theirs.Labels = "9", map[string]string{"app": "web"}
			return append(objs, theirs), nil
		}, ForeignChanged, "label app"},
		{"a finalizer put on a foreign object whose status moves", func(objs []Object, exp *Expectation) ([]Object, []releaseapply.Effect) {
			theirs := obj(deploymentsGVR, "other", "api", "their-dep")
			exp.Foreign = append(exp.Foreign, theirs)
			theirs.ResourceVersion, theirs.Finalizers = "9", []string{"example.com/hold"}
			return append(objs, theirs), nil
		}, ForeignChanged, "finalizers"},
		{"a served object under another component's root", func(objs []Object, exp *Expectation) ([]Object, []releaseapply.Effect) {
			exp.Active["api-root"] = true
			objs = append(objs, obj(rootsGVR, "env", "api-r1", "api-root"))
			exp.Served = append(exp.Served, Served{Ref: Ref{GR: servicesGVR.GroupResource(), Namespace: "env", Name: "web"}, Root: "api-root"})
			return objs, nil
		}, Missing, "under root api-root"},
		{"an active root gone", func(objs []Object, exp *Expectation) ([]Object, []releaseapply.Effect) {
			exp.Active["gone-root"] = true
			return objs, nil
		}, Missing, "gone-root"},
		{"a foreign owner reference that stopped blocking its owner's deletion", func(objs []Object, exp *Expectation) ([]Object, []releaseapply.Effect) {
			yes := true
			theirs := obj(deploymentsGVR, "other", "api", "their-dep")
			theirs.Owners = []metav1.OwnerReference{{UID: "their-root", Name: "api-r1", BlockOwnerDeletion: &yes}}
			exp.Foreign = append(exp.Foreign, theirs)
			now := theirs
			now.ResourceVersion, now.Owners = "9", []metav1.OwnerReference{{UID: "their-root", Name: "api-r1"}}
			return append(objs, now), nil
		}, ForeignChanged, "owners"},
		{"a label under the key of a controller's annotation", func(objs []Object, exp *Expectation) ([]Object, []releaseapply.Effect) {
			exp.ControllerMetadata = func(_ schema.GroupResource, field MetadataField, key string) bool {
				return field == FieldAnnotation && key == "deployment.kubernetes.io/revision"
			}
			theirs := obj(deploymentsGVR, "other", "api", "their-dep")
			exp.Foreign = append(exp.Foreign, theirs)
			theirs.ResourceVersion, theirs.Labels = "9", map[string]string{"deployment.kubernetes.io/revision": "x"}
			return append(objs, theirs), nil
		}, ForeignChanged, "label deployment.kubernetes.io/revision"},
		{"a refused collection delete over a foreign object", func(objs []Object, exp *Expectation) ([]Object, []releaseapply.Effect) {
			theirs := obj(budgetsGVR, "env", "their-budget", "their-pdb")
			exp.Foreign = append(exp.Foreign, theirs)
			return append(objs, theirs), []releaseapply.Effect{{Verb: releaseapply.VerbDeleteCollection, Resource: budgetsGVR, Namespace: "env", Outcome: releaseapply.OutcomeRefused, Code: 403}}
		}, ForeignWrite, "their-pdb"},
		{"a refused write to a foreign object", func(objs []Object, _ *Expectation) ([]Object, []releaseapply.Effect) {
			return objs, []releaseapply.Effect{{Verb: "patch", Resource: configMapsGVR, Namespace: "other", Name: "web", Outcome: releaseapply.OutcomeRefused, Code: 409}}
		}, ForeignWrite, "theirs"},
		{"a write outside the environment", func(objs []Object, _ *Expectation) ([]Object, []releaseapply.Effect) {
			return objs, []releaseapply.Effect{{Verb: "create", Resource: configMapsGVR, Namespace: "kube-system", Name: "x", Outcome: releaseapply.OutcomeIndeterminate}}
		}, ForeignWrite, "kube-system"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objs, exp := served()
			objs, effects := tc.change(objs, &exp)
			v := Check(objs, exp, effects)
			found := false
			for _, x := range v {
				found = found || x.Kind == tc.want && strings.Contains(x.String(), tc.object)
			}
			if !found {
				t.Fatalf("violations %v, want a %s of %s", v, tc.want, tc.object)
			}
		})
	}
}

// Whether an object is served does not depend on the order of the listing, even through a
// cycle of owners.
func TestCheckDoesNotDependOnTheListingOrder(t *testing.T) {
	objs, exp := served()
	a := obj(configMapsGVR, "env", "a", "a", "b", "root")
	b := obj(configMapsGVR, "env", "b", "b", "a")
	for _, order := range [][]Object{{a, b}, {b, a}} {
		if v := Check(append(slices.Clone(objs), order...), exp, nil); len(v) != 0 {
			t.Errorf("listed as %s, %s: %v", order[0].Name, order[1].Name, v)
		}
	}
}

// A label, annotation or finalizer that the object's controller sets on its own is no write.
func TestCheckLeavesOutWhatTheControllerSets(t *testing.T) {
	objs, exp := served()
	theirs := obj(deploymentsGVR, "other", "api", "their-dep")
	exp.Foreign = append(exp.Foreign, theirs)
	exp.ControllerMetadata = func(_ schema.GroupResource, field MetadataField, key string) bool {
		return field == FieldAnnotation && key == "deployment.kubernetes.io/revision"
	}
	theirs.ResourceVersion, theirs.Annotations = "9", map[string]string{"deployment.kubernetes.io/revision": "1"}
	if v := Check(append(objs, theirs), exp, nil); len(v) != 0 {
		t.Fatal(v)
	}
}
