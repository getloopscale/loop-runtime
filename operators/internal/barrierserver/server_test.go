// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrierserver_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/barrierserver"
)

const operator = "system:serviceaccount:loop-runtime-system:loop-runtime-delivery-operator"

// apiServer answers what a client of the API server asks to read one namespace: discovery,
// and the GET of the namespace, which it counts. Any other request about namespaces (a LIST
// or a WATCH, as an informer would make) is recorded too.
type apiServer struct {
	mu     sync.Mutex
	labels map[string]string
	gets   int
	others []string
}

func (s *apiServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	write := func(v any) {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case r.URL.Path == "/api":
		write(metav1.APIVersions{TypeMeta: metav1.TypeMeta{Kind: "APIVersions"}, Versions: []string{"v1"}})
	case r.URL.Path == "/apis":
		write(metav1.APIGroupList{TypeMeta: metav1.TypeMeta{Kind: "APIGroupList", APIVersion: "v1"}})
	case r.URL.Path == "/api/v1":
		write(metav1.APIResourceList{TypeMeta: metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"}, GroupVersion: "v1", APIResources: []metav1.APIResource{
			{Name: "namespaces", Kind: "Namespace", Verbs: []string{"get", "list", "watch"}},
			{Name: "configmaps", Kind: "ConfigMap", Namespaced: true, Verbs: []string{"get", "list", "watch", "create", "update"}},
		}})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/shop-production" && r.URL.Query().Get("watch") == "":
		s.gets++
		labels := map[string]string{}
		for k, v := range s.labels {
			labels[k] = v
		}
		write(corev1.Namespace{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
			ObjectMeta: metav1.ObjectMeta{Name: "shop-production", UID: "ns-uid", Labels: labels}})
	default:
		s.others = append(s.others, r.Method+" "+r.URL.String())
		http.Error(w, "not served", http.StatusNotFound)
	}
}

// The cleanup admission of a cell's server decides each write on the namespace read from the
// API server for that write (#1296, #1298): one GET per decision, and nothing an informer would
// ask. A namespace marked for cleanup between two writes refuses the second, with no wait for a
// cache to catch up.
func TestServerDecidesEachCleanupWriteOnALiveRead(t *testing.T) {
	api := &apiServer{labels: map[string]string{}}
	srv := httptest.NewServer(api)
	defer srv.Close()
	live, err := barrierserver.NewLiveClient(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	h, err := barrierserver.Handler(barrierserver.Config{Operator: operator, Namespace: "loop-runtime-system"}, live)
	if err != nil {
		t.Fatal(err)
	}
	decide := func(name string) *admissionv1.AdmissionResponse {
		t.Helper()
		req := &admissionv1.AdmissionRequest{UID: types.UID("write-" + name), Operation: admissionv1.Create, Namespace: "shop-production", Name: name,
			Resource: metav1.GroupVersionResource{Version: "v1", Resource: "configmaps"},
			UserInfo: authenticationv1.UserInfo{Username: "system:serviceaccount:shop:app"}}
		body, err := json.Marshal(admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: req})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, barrierserver.CleanupPath, bytes.NewReader(body)))
		var out admissionv1.AdmissionReview
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Response == nil {
			t.Fatalf("the review of %s: HTTP %d, %s", name, rec.Code, strings.TrimSpace(rec.Body.String()))
		}
		return out.Response
	}
	if got := decide("before"); !got.Allowed {
		t.Fatalf("a CREATE in a namespace not marked for cleanup was refused: %v", got.Result)
	}
	api.mu.Lock()
	api.labels[barrier.CleanupLabel] = "shop"
	api.mu.Unlock()
	if got := decide("after"); got.Allowed {
		t.Error("a CREATE in the namespace marked for cleanup since the last write was admitted")
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.gets != 2 {
		t.Errorf("the server read the namespace %d times for two writes, want once each", api.gets)
	}
	if len(api.others) > 0 {
		t.Errorf("the server made requests that are no read of one namespace: %v", api.others)
	}
}

// The exclusion lets every system creator create in an environment's namespace (#1296): the
// barrier puts their CREATEs there on record, so a system creator the exclusion refused would
// leave a new environment's namespace without its ServiceAccount or CA, whatever the
// exclusion's own list of control plane users holds.
func TestExclusionAdmitsEverySystemCreator(t *testing.T) {
	api := &apiServer{labels: map[string]string{}}
	srv := httptest.NewServer(api)
	defer srv.Close()
	live, err := barrierserver.NewLiveClient(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	h, err := barrierserver.Handler(barrierserver.Config{Operator: operator, Namespace: "loop-runtime-system", SystemCreators: barrier.SystemCreators,
		ExclusionSystem: []string{"system:serviceaccount:kube-system:replicaset-controller"}}, live)
	if err != nil {
		t.Fatal(err)
	}
	decide := func(username string) *admissionv1.AdmissionResponse {
		t.Helper()
		req := &admissionv1.AdmissionRequest{UID: "create", Operation: admissionv1.Create, Namespace: "shop-production", Name: "default",
			Resource: metav1.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}, UserInfo: authenticationv1.UserInfo{Username: username}}
		body, err := json.Marshal(admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: req})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, barrierserver.ExclusionPath, bytes.NewReader(body)))
		var out admissionv1.AdmissionReview
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Response == nil {
			t.Fatalf("the review: HTTP %d, %s", rec.Code, strings.TrimSpace(rec.Body.String()))
		}
		return out.Response
	}
	for _, creator := range barrier.SystemCreators {
		if got := decide(creator); !got.Allowed {
			t.Errorf("the exclusion refuses the system creator %s: %v", creator, got.Result)
		}
	}
	if got := decide("system:serviceaccount:shop:app"); got.Allowed {
		t.Error("the exclusion admits a CREATE of a user that is no system creator")
	}
}

// Each path reaches its own handler (#1296): four reviews, the operator's and a tenant's
// CREATE of a ConfigMap and of a Deployment in an environment's namespace marked for cleanup,
// get from each handler a pattern of answers no other handler gives.
func TestEachPathReachesItsHandler(t *testing.T) {
	api := &apiServer{labels: map[string]string{barrier.EnvironmentLabel: "shop", barrier.CleanupLabel: "shop"}}
	srv := httptest.NewServer(api)
	defer srv.Close()
	live, err := barrierserver.NewLiveClient(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	h, err := barrierserver.Handler(barrierserver.Config{Operator: operator, Namespace: "loop-runtime-system", SystemCreators: barrier.SystemCreators}, live)
	if err != nil {
		t.Fatal(err)
	}
	configMap := metav1.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	deployment := metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	raw := map[string]string{
		"configmaps":  `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"x","namespace":"shop-production"}}`,
		"deployments": `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"x","namespace":"shop-production"},"spec":{"replicas":1}}`,
	}
	answers := func(path string) [4]bool {
		var out [4]bool
		i := 0
		for _, username := range []string{operator, "system:serviceaccount:shop:app"} {
			for _, res := range []metav1.GroupVersionResource{configMap, deployment} {
				req := &admissionv1.AdmissionRequest{UID: "write", Operation: admissionv1.Create, Namespace: "shop-production", Name: "x", Resource: res,
					UserInfo: authenticationv1.UserInfo{Username: username}}
				req.Object.Raw = []byte(raw[res.Resource])
				body, err := json.Marshal(admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: req})
				if err != nil {
					t.Fatal(err)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body)))
				var review admissionv1.AdmissionReview
				if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &review) != nil || review.Response == nil {
					t.Fatalf("%s: HTTP %d, %s", path, rec.Code, strings.TrimSpace(rec.Body.String()))
				}
				out[i] = review.Response.Allowed
				i++
			}
		}
		return out
	}
	// Admitted: the operator's ConfigMap, the operator's Deployment, the tenant's ConfigMap,
	// the tenant's Deployment.
	for path, want := range map[string][4]bool{
		// The fence takes only the operator's writes, and finds no options in a bare review.
		barrierserver.BarrierPath: {false, false, true, true},
		// A namespace created again for cleanup takes no CREATE.
		barrierserver.CleanupPath: {false, false, false, false},
		// Only the operator creates in an environment's namespace.
		barrierserver.ExclusionPath: {true, true, false, false},
		// A Deployment whose ScaledObject cannot be read is refused.
		barrierserver.ScaleGuardPath: {true, false, true, false},
	} {
		if got := answers(path); got != want {
			t.Errorf("%s answers %v, want %v: another handler serves it", path, got, want)
		}
	}
}
