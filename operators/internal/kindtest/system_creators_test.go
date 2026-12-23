// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/discovery"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// creation is one CREATE in the API server's audit log.
type creation struct {
	User      string
	Object    string // group/resource/name
	Succeeded bool
}

// creationsIn reads the audit log for the CREATEs in namespace. The API server writes the log
// as it goes, so a last line with no newline yet is not read; any other line that is not an
// event fails the test, rather than being skipped.
func creationsIn(t *testing.T, namespace string) []creation {
	t.Helper()
	b, err := os.ReadFile(os.Getenv("KIND_AUDIT_LOG"))
	if err != nil {
		t.Fatalf("the API server's audit log: %v", err)
	}
	lines := strings.Split(string(b), "\n")
	lines = lines[:len(lines)-1]
	var out []creation
	for i, line := range lines {
		var e struct {
			Stage string `json:"stage"`
			Verb  string `json:"verb"`
			User  struct {
				Username string `json:"username"`
			} `json:"user"`
			ObjectRef *struct {
				APIGroup    string `json:"apiGroup"`
				Resource    string `json:"resource"`
				Namespace   string `json:"namespace"`
				Name        string `json:"name"`
				Subresource string `json:"subresource"`
			} `json:"objectRef"`
			ResponseStatus *struct {
				Code int `json:"code"`
			} `json:"responseStatus"`
		}
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("line %d of the audit log is not an event: %v", i+1, err)
		}
		if e.Stage != "ResponseComplete" || e.Verb != "create" || e.ObjectRef == nil ||
			e.ObjectRef.Namespace != namespace || e.ObjectRef.Subresource != "" {
			continue
		}
		out = append(out, creation{User: e.User.Username,
			Object:    e.ObjectRef.APIGroup + "/" + e.ObjectRef.Resource + "/" + e.ObjectRef.Name,
			Succeeded: e.ResponseStatus != nil && e.ResponseStatus.Code < 300})
	}
	return out
}

// awaitAudited reads the audit log until it holds a successful CREATE of each object, or fails
// at the deadline: an object is stored before the API server writes the end of its request to
// the log.
func awaitAudited(t *testing.T, namespace string, objects ...string) []creation {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		got := creationsIn(t, namespace)
		if !slices.ContainsFunc(objects, func(o string) bool {
			return !slices.ContainsFunc(got, func(c creation) bool { return c.Object == o && c.Succeeded })
		}) {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("the audit log holds no successful CREATE of each of %v in %s after a minute: %v", objects, namespace, got)
		}
		<-tick.C
	}
}

// The cleanup admission sends the CREATEs of barrier.SystemCreators whatever the API server's
// namespace cache sees, and leaves every other write in a namespace marked for cleanup to a
// registration chosen by that cache (#1249). That is enough only if no one else creates in a
// new namespace: this measures it in the cell. A new namespace, once the service account
// controller and the root CA publisher have acted, holds only what they created, and the
// audit log names no other creator in it. Events are left out: they expire on their own. The
// measure covers what is created by the time both controllers have acted, which is when the
// operator's cleanup namespace takes writes from the controllers of every namespace; a
// controller that created later in a new namespace would not show here.
func TestOnlyTheSystemCreatorsWriteInANewNamespace(t *testing.T) {
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "creators-", Labels: map[string]string{runLabel: runID}}}
	if err := admin.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), ns) })
	// The two controllers act on the namespace's creation; the test waits for what they create.
	for _, want := range []struct {
		resource schema.GroupVersionResource
		name     string
	}{
		{corev1.SchemeGroupVersion.WithResource("serviceaccounts"), "default"},
		{corev1.SchemeGroupVersion.WithResource("configmaps"), "kube-root-ca.crt"},
	} {
		awaitCreated(t, want.resource, ns.Name, want.name)
	}
	creations := awaitAudited(t, ns.Name, "/serviceaccounts/default", "/configmaps/kube-root-ca.crt")
	creators := map[string]string{}
	for _, c := range creations {
		if !slices.Contains(barrier.SystemCreators, c.User) {
			t.Errorf("%s created %s in a new namespace, and the cleanup admission does not send its CREATEs whatever the cache sees (succeeded %v)",
				c.User, c.Object, c.Succeeded)
		}
		if c.Succeeded {
			creators[c.Object] = c.User
		}
	}
	t.Logf("the creators in a new namespace, as the audit log names them: %v", creators)
	// Every object stored there has its CREATE in the audit log, by one of them.
	lists, err := discovery.NewDiscoveryClientForConfigOrDie(adminCfg).ServerPreferredNamespacedResources()
	if err != nil {
		// A group discovery could not serve is a kind of object this measure would not see.
		t.Fatalf("discover the namespaced resources: %v", err)
	}
	for _, l := range lists {
		gv, err := schema.ParseGroupVersion(l.GroupVersion)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range l.APIResources {
			if !slices.Contains(r.Verbs, "list") || strings.Contains(r.Name, "/") || r.Name == "events" {
				continue
			}
			items, err := adminDyn.Resource(gv.WithResource(r.Name)).Namespace(ns.Name).List(ctx, metav1.ListOptions{})
			if err != nil {
				t.Fatalf("list %s in the new namespace: %v", r.Name, err)
			}
			for _, item := range items.Items {
				if _, ok := creators[gv.Group+"/"+r.Name+"/"+item.GetName()]; !ok {
					t.Errorf("%s %s is in the new namespace, with no CREATE by a system creator in the audit log", r.Name, item.GetName())
				}
			}
		}
	}
	if len(creators) == 0 {
		t.Fatalf("no CREATE in namespace %s is in the audit log: the measure reads nothing", ns.Name)
	}
}

// awaitCreated waits for the object to be created: a list, then a watch from the list's
// resourceVersion, so no creation falls between the two.
func awaitCreated(t *testing.T, resource schema.GroupVersionResource, namespace, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	selector := fields.OneTermEqualSelector("metadata.name", name).String()
	r := adminDyn.Resource(resource).Namespace(namespace)
	list, err := r.List(ctx, metav1.ListOptions{FieldSelector: selector})
	if err != nil {
		t.Fatalf("list %s %s: %v", resource.Resource, name, err)
	}
	if len(list.Items) > 0 {
		return
	}
	w, err := r.Watch(ctx, metav1.ListOptions{FieldSelector: selector, ResourceVersion: list.GetResourceVersion()})
	if err != nil {
		t.Fatalf("watch %s %s: %v", resource.Resource, name, err)
	}
	defer w.Stop()
	for e := range w.ResultChan() {
		if e.Type == watch.Added {
			return
		}
	}
	t.Fatalf("%s %s was not created in namespace %s: %v", resource.Resource, name, namespace, ctx.Err())
}
