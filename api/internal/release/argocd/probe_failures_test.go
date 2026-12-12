// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argocd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The tree and events below have the shape Argo CD's API returns: the
// Application's resource tree, where a pod points at its ReplicaSet and the
// ReplicaSet at its Deployment or Rollout, and the Kubernetes events of one
// resource of the tree.
const probeTree = `{"nodes":[
 {"kind":"Rollout","group":"argoproj.io","namespace":"tn-1","name":"proj-1-web","uid":"ro-web"},
 {"kind":"ReplicaSet","group":"apps","namespace":"tn-1","name":"proj-1-web-6c8f","uid":"rs-web",
  "parentRefs":[{"kind":"Rollout","group":"argoproj.io","namespace":"tn-1","name":"proj-1-web","uid":"ro-web"}]},
 {"kind":"Pod","namespace":"tn-1","name":"proj-1-web-6c8f-a1","uid":"pod-web-1",
  "parentRefs":[{"kind":"ReplicaSet","group":"apps","namespace":"tn-1","name":"proj-1-web-6c8f","uid":"rs-web"}]},
 {"kind":"Deployment","group":"apps","namespace":"tn-1","name":"proj-1-web-worker","uid":"dep-worker"},
 {"kind":"ReplicaSet","group":"apps","namespace":"tn-1","name":"proj-1-web-worker-77","uid":"rs-worker",
  "parentRefs":[{"kind":"Deployment","group":"apps","namespace":"tn-1","name":"proj-1-web-worker","uid":"dep-worker"}]},
 {"kind":"Pod","namespace":"tn-1","name":"proj-1-web-worker-77-b2","uid":"pod-worker-1",
  "parentRefs":[{"kind":"ReplicaSet","group":"apps","namespace":"tn-1","name":"proj-1-web-worker-77","uid":"rs-worker"}]}
]}`

var probeEvents = map[string]string{
	"pod-web-1": `{"items":[
	 {"reason":"BackOff","message":"Back-off restarting failed container web in pod proj-1-web-6c8f-a1","count":2,
	  "involvedObject":{"fieldPath":"spec.containers{web}"},"lastTimestamp":"2026-12-10T10:05:00Z"},
	 {"reason":"Unhealthy","message":"Readiness probe failed: HTTP probe failed with statuscode: 500","count":4,
	  "involvedObject":{"fieldPath":"spec.containers{web}"},"lastTimestamp":"2026-12-10T10:01:00Z"},
	 {"reason":"Unhealthy","message":"Readiness probe failed: HTTP probe failed with statuscode: 404","count":12,
	  "involvedObject":{"fieldPath":"spec.containers{web}"},"lastTimestamp":null,"eventTime":"2026-12-10T10:04:00.000000Z"},
	 {"reason":"Pulled","message":"Container image already present on machine","count":1,
	  "involvedObject":{"fieldPath":"spec.containers{web}"},"lastTimestamp":"2026-12-10T10:06:00Z"}
	]}`,
	"pod-worker-1": `{"items":[
	 {"reason":"Unhealthy","message":"Readiness probe failed: HTTP probe failed with statuscode: 503","count":1,
	  "involvedObject":{"fieldPath":"spec.containers{worker}"},"lastTimestamp":"2026-12-10T10:09:00Z"}
	]}`,
}

func newProbeServer(t *testing.T, events map[string]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/applications/tn-1-proj-1-production/resource-tree":
			_, _ = w.Write([]byte(probeTree))
		case "/api/v1/applications/tn-1-proj-1-production/events":
			q := r.URL.Query()
			body, ok := events[q.Get("resourceUID")]
			if !ok || q.Get("resourceNamespace") != "tn-1" || q.Get("resourceName") == "" {
				http.Error(w, "unexpected events query "+r.URL.RawQuery, http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	}))
}

// The most recent probe failure of the workload's pods is what explains a
// release that never became healthy; a later restart back-off does not hide it,
// and pods of another workload whose name shares the prefix do not count.
func TestProbeFailuresReturnsTheLatestProbeFailureOfEachWorkload(t *testing.T) {
	server := newProbeServer(t, probeEvents)
	defer server.Close()
	client := mustNewSyncClient(t, SyncClientConfig{BaseURL: server.URL, Token: "t"})

	got, err := client.ProbeFailures(context.Background(), "tn-1-proj-1-production", []string{"proj-1-web"})

	if err != nil {
		t.Fatalf("ProbeFailures: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected one failure, got %+v", got)
	}
	f := got[0]
	if f.Workload != "proj-1-web" || f.Container != "web" || f.Reason != "Unhealthy" || f.Count != 12 ||
		f.Message != "Readiness probe failed: HTTP probe failed with statuscode: 404" {
		t.Errorf("unexpected failure %+v", f)
	}
}

func TestProbeFailuresFallsBackToTheRestartBackOff(t *testing.T) {
	events := map[string]string{
		"pod-web-1": `{"items":[
		 {"reason":"BackOff","message":"Back-off restarting failed container web in pod proj-1-web-6c8f-a1","count":5,
		  "involvedObject":{"fieldPath":"spec.containers{web}"},"lastTimestamp":"2026-12-10T10:05:00Z"}]}`,
		"pod-worker-1": probeEvents["pod-worker-1"],
	}
	server := newProbeServer(t, events)
	defer server.Close()
	client := mustNewSyncClient(t, SyncClientConfig{BaseURL: server.URL, Token: "t"})

	got, err := client.ProbeFailures(context.Background(), "tn-1-proj-1-production", []string{"proj-1-web", "proj-1-web-worker"})

	if err != nil {
		t.Fatalf("ProbeFailures: %v", err)
	}
	byWorkload := map[string]string{}
	for _, f := range got {
		byWorkload[f.Workload] = f.Reason + " " + f.Container
	}
	if byWorkload["proj-1-web"] != "BackOff web" || byWorkload["proj-1-web-worker"] != "Unhealthy worker" {
		t.Errorf("unexpected failures %+v", got)
	}
}

func TestProbeFailuresReportsAnUnreadableTree(t *testing.T) {
	server := newProbeServer(t, probeEvents)
	defer server.Close()
	client := mustNewSyncClient(t, SyncClientConfig{BaseURL: server.URL, Token: "t"})

	if _, err := client.ProbeFailures(context.Background(), "missing-app", []string{"proj-1-web"}); err == nil {
		t.Fatal("expected an error for an Application whose tree cannot be read")
	}
}
