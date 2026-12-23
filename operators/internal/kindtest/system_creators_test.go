// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"bufio"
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
	Resource  string
	Name      string
	Succeeded bool
}

// creationsIn reads the audit log for the CREATEs in namespace.
func creationsIn(t *testing.T, namespace string) []creation {
	t.Helper()
	f, err := os.Open(os.Getenv("KIND_AUDIT_LOG"))
	if err != nil {
		t.Fatalf("the API server's audit log: %v", err)
	}
	defer func() { _ = f.Close() }()
	var out []creation
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 1<<24)
	for sc.Scan() {
		var e struct {
			Stage string `json:"stage"`
			Verb  string `json:"verb"`
			User  struct {
				Username string `json:"username"`
			} `json:"user"`
			ObjectRef *struct {
				Resource    string `json:"resource"`
				Namespace   string `json:"namespace"`
				Name        string `json:"name"`
				Subresource string `json:"subresource"`
			} `json:"objectRef"`
			ResponseStatus *struct {
				Code int `json:"code"`
			} `json:"responseStatus"`
		}
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.Stage != "ResponseComplete" || e.Verb != "create" ||
			e.ObjectRef == nil || e.ObjectRef.Namespace != namespace || e.ObjectRef.Subresource != "" {
			continue
		}
		out = append(out, creation{User: e.User.Username, Resource: e.ObjectRef.Resource, Name: e.ObjectRef.Name,
			Succeeded: e.ResponseStatus != nil && e.ResponseStatus.Code < 300})
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read the audit log: %v", err)
	}
	return out
}

// The cleanup admission sends the CREATEs of barrier.SystemCreators whatever the API server's
// namespace cache sees, and leaves every other write in a namespace marked for cleanup to a
// registration chosen by that cache (#1249). That is enough only if no one else creates in a
// new namespace: this measures it in the cell. A new namespace, once the service account
// controller and the root CA publisher have acted, holds only what they created, and the
// audit log names no other creator in it. Events are left out: they expire on their own.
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
	creations := creationsIn(t, ns.Name)
	creators := map[string]string{}
	for _, c := range creations {
		if !slices.Contains(barrier.SystemCreators, c.User) {
			t.Errorf("%s created %s %s in a new namespace, and the cleanup admission does not send its CREATEs whatever the cache sees (succeeded %v)",
				c.User, c.Resource, c.Name, c.Succeeded)
		}
		if c.Succeeded {
			creators[c.Resource+"/"+c.Name] = c.User
		}
	}
	t.Logf("the creators in a new namespace, as the audit log names them: %v", creators)
	// Every object stored there has its CREATE in the audit log, by one of them.
	lists, err := discovery.NewDiscoveryClientForConfigOrDie(adminCfg).ServerPreferredNamespacedResources()
	if err != nil && !discovery.IsGroupDiscoveryFailedError(err) {
		t.Fatal(err)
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
				if _, ok := creators[r.Name+"/"+item.GetName()]; !ok {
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
