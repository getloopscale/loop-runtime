// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/pkg/domain"
)

const (
	testEnvironmentUID = "0b9c5f0e-2a4d-4f7e-9c11-3d2b7a6e8f90"
	testOperationID    = "6f1c3f6e-8a43-5b1e-9d1f-0c2a4b6d8e10"
)

func revision(n int64) *int64 { return &n }

// deliveredState is the outbox of an environment of cell-1 whose first deploy, of release
// rel-1, was delivered and decided.
func deliveredState() DeliveryState {
	return DeliveryState{
		Environment: &DeliveryEnvironment{UID: testEnvironmentUID, TenantID: "tn-a", ProjectID: "web", Environment: "production",
			CellID: "cell-1", PlacementEpoch: 3, LastRevision: 1, ActiveRevision: revision(1)},
		Revisions: []int64{1},
		Operations: []DeliveryOperation{{ID: testOperationID, Kind: "deploy", State: "succeeded", Revision: 1, ReleaseID: "rel-1",
			TerminalEventKey: DeliveryEventKey(testEnvironmentUID, testOperationID, "succeeded")}},
		Commands: []DeliveryCommand{{ID: "c-1", CellID: "cell-1", Kind: "apply", State: "acknowledged", Revision: 1, PlacementEpoch: 3}},
		Events:   []DeliveryEvent{{Key: DeliveryEventKey(testEnvironmentUID, testOperationID, "succeeded"), Type: "deploy.succeeded"}},
	}
}

func TestDeliveredFirstRevision_AcceptsOneDeliveredAndDecidedDeploy(t *testing.T) {
	if err := DeliveredFirstRevision(deliveredState(), "cell-1", "rel-1"); err != nil {
		t.Fatal(err)
	}
}

// Each part of step 3 of the journey fails it alone, naming what differs.
func TestDeliveredFirstRevision_NamesEachDifference(t *testing.T) {
	cases := map[string]struct {
		change func(*DeliveryState)
		want   string
	}{
		"not registered":          {func(s *DeliveryState) { s.Environment = nil }, "not registered"},
		"another cell":            {func(s *DeliveryState) { s.Environment.CellID = "cell-0" }, "on cell-0"},
		"a second revision":       {func(s *DeliveryState) { s.Revisions = []int64{1, 2} }, "[1 2]"},
		"no active revision":      {func(s *DeliveryState) { s.Environment.ActiveRevision = nil }, "active_revision is NULL"},
		"in flight":               {func(s *DeliveryState) { s.Operations[0].State = "in_flight" }, "deploy in_flight"},
		"another release":         {func(s *DeliveryState) { s.Operations[0].ReleaseID = "rel-0" }, "release rel-0"},
		"two operations":          {func(s *DeliveryState) { s.Operations = append(s.Operations, s.Operations[0]) }, "2 operations"},
		"no event":                {func(s *DeliveryState) { s.Events = nil }, "0 deploy.succeeded events"},
		"two events":              {func(s *DeliveryState) { s.Events = append(s.Events, s.Events[0]) }, "2 deploy.succeeded events"},
		"an event of another key": {func(s *DeliveryState) { s.Events[0].Key = "delivery/x/y/succeeded" }, `key "delivery/x/y/succeeded"`},
		"a pending command":       {func(s *DeliveryState) { s.Commands[0].State = "pending" }, "apply pending"},
		"another epoch":           {func(s *DeliveryState) { s.Commands[0].PlacementEpoch = 2 }, "placement epoch 2, the environment's is 3"},
		"a second command":        {func(s *DeliveryState) { s.Commands = append(s.Commands, s.Commands[0]) }, "2 commands"},
		"another command cell":    {func(s *DeliveryState) { s.Commands[0].CellID = "cell-0" }, "went to cell-0"},
	}
	for name, c := range cases {
		state := deliveredState()
		c.change(&state)
		err := DeliveredFirstRevision(state, "cell-1", "rel-1")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error with %q", name, err, c.want)
		}
	}
}

func TestReplayChangedNothing_RefusesAnyNewRevisionOperationOrCommand(t *testing.T) {
	before := deliveredState()
	if err := ReplayChangedNothing(before, deliveredState()); err != nil {
		t.Fatalf("an unchanged outbox: %v", err)
	}
	for name, change := range map[string]func(*DeliveryState){
		"revision":  func(s *DeliveryState) { s.Revisions = append(s.Revisions, 2); s.Environment.LastRevision = 2 },
		"operation": func(s *DeliveryState) { s.Operations = append(s.Operations, DeliveryOperation{ID: "op-2"}) },
		"command":   func(s *DeliveryState) { s.Commands = append(s.Commands, DeliveryCommand{ID: "c-2"}) },
		"replaced":  func(s *DeliveryState) { s.Commands[0].ID = "c-9" },
	} {
		after := deliveredState()
		change(&after)
		if err := ReplayChangedNothing(before, after); err == nil {
			t.Errorf("a new %s passed", name)
		}
	}
}

// The address the reader connects with never appears in an error, and every transaction of
// the connection is read-only.
func TestReadOnlyConnConfig_IsReadOnlyAndNeverRepeatsTheAddress(t *testing.T) {
	password := fixturePassword(t)
	address := url.URL{Scheme: "postgres", User: url.UserPassword("worker", password), Host: "10.0.0.1:5432",
		Path: "/loop_runtime", RawQuery: "sslmode=require"}
	config, err := ReadOnlyConnConfig(address.String())
	if err != nil {
		t.Fatal(err)
	}
	if config.RuntimeParams["default_transaction_read_only"] != "on" {
		t.Errorf("runtime parameters %v: the transactions are not read-only", config.RuntimeParams)
	}
	if _, err := ReadOnlyConnConfig("postgres://worker:" + password + "@[::1"); err == nil || strings.Contains(err.Error(), password) {
		t.Errorf("a bad address: %v", err)
	}
	if got := redactPostgresError(errors.New("failed: host=a user=w password=" + password + " dbname=x")); strings.Contains(got, password) {
		t.Errorf("redacted error %q keeps the password", got)
	}
}

// fixturePassword is a password made for one test run, so no credential is written in the test.
func fixturePassword(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(raw)
}

func TestGitLinesOfBuildLog_FindsGitAndRefusesAnEmptyLog(t *testing.T) {
	log := BuildLog{Entries: []struct {
		Content string `json:"content"`
	}{{Content: "step source: unpack the archive ch-1234\nbuildkit: exporting layers"}, {Content: "Cloning into '/workspace/src'...\n+ git fetch origin main"}}}
	got, err := GitLinesOfBuildLog(log)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !strings.Contains(got[0], "Cloning into") || !strings.Contains(got[1], "git fetch") {
		t.Errorf("git lines %q", got)
	}
	log.Entries = log.Entries[:1]
	if got, err := GitLinesOfBuildLog(log); err != nil || len(got) != 0 {
		t.Errorf("a log without git: %q, %v", got, err)
	}
	if _, err := GitLinesOfBuildLog(BuildLog{}); err == nil {
		t.Error("an empty log proved git did not run")
	}
}

func TestArgoApplicationsOfTenant_ByLabelOrNameAndNoneWithoutTheResource(t *testing.T) {
	kubectl := func(_ context.Context, args ...string) (string, error) {
		switch args[1] {
		case "core":
			return `{"items":[
				{"metadata":{"name":"tn-a-web-production","namespace":"argocd","labels":{}}},
				{"metadata":{"name":"renamed","namespace":"argocd","labels":{"runtime.getloopscale.com/tenant":"tn-a"}}},
				{"metadata":{"name":"tn-ab-web-production","namespace":"argocd","labels":{"runtime.getloopscale.com/tenant":"tn-ab"}}}]}`, nil
		case "cell-1":
			return "", errors.New(`kubectl get: exit status 1: error: the server doesn't have a resource type "applications"`)
		}
		return "", errors.New("connection refused")
	}
	got, err := ArgoApplicationsOfTenant(context.Background(), kubectl, []string{"core", "cell-1"}, "tn-a")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"core/argocd/tn-a-web-production", "core/argocd/renamed"}; !slices.Equal(got, want) {
		t.Errorf("Applications %v, want %v", got, want)
	}
	if _, err := ArgoApplicationsOfTenant(context.Background(), kubectl, []string{"build"}, "tn-a"); err == nil {
		t.Error("a cluster that could not be read counted as one without Applications")
	}
}

func TestGiteaRepositoriesOfTenant_FailsWithoutAGiteaPod(t *testing.T) {
	kubectl := func(_ context.Context, args ...string) (string, error) {
		if slices.Contains(args, "exec") {
			t.Fatalf("exec without a pod: %v", args)
		}
		return "", nil
	}
	if _, err := GiteaRepositoriesOfTenant(context.Background(), kubectl, "core", "tn-a"); err == nil {
		t.Error("no Gitea pod proved no repository")
	}
	kubectl = func(_ context.Context, args ...string) (string, error) {
		if slices.Contains(args, "exec") {
			if args[len(args)-1] != "tn-a" {
				t.Errorf("the tenant is not the script's argument: %v", args)
			}
			return "/data/git/gitea-repositories/loop-runtime/tn-a-gitops.git\n", nil
		}
		return "gitea-0", nil
	}
	got, err := GiteaRepositoriesOfTenant(context.Background(), kubectl, "core", "tn-a")
	if err != nil || len(got) != 1 {
		t.Errorf("repositories %v, %v", got, err)
	}
}

func TestParseOperatorRelease_AtFirstRevision(t *testing.T) {
	raw := `{"kind":"EnvironmentRelease","metadata":{"uid":"r-uid"},"spec":{"revision":1,"identity":{"environmentUID":"` + testEnvironmentUID + `"}},
		"status":{"observedRevision":1,"conditions":[{"type":"Ready","status":"True"}]}}`
	r, err := ParseOperatorRelease(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.AtFirstRevision(testEnvironmentUID); err != nil {
		t.Errorf("a Ready release at revision 1: %v", err)
	}
	for name, changed := range map[string]OperatorRelease{
		"not observed": {UID: r.UID, EnvironmentUID: r.EnvironmentUID, Revision: 1, ObservedRevision: 0, Ready: true},
		"not ready":    {UID: r.UID, EnvironmentUID: r.EnvironmentUID, Revision: 1, ObservedRevision: 1},
		"revision 2":   {UID: r.UID, EnvironmentUID: r.EnvironmentUID, Revision: 2, ObservedRevision: 2, Ready: true},
		"another env":  {UID: r.UID, EnvironmentUID: "other", Revision: 1, ObservedRevision: 1, Ready: true},
	} {
		if err := changed.AtFirstRevision(testEnvironmentUID); err == nil {
			t.Errorf("%s passed", name)
		}
	}
	if _, err := ParseOperatorRelease(`{"kind":"ConfigMap","metadata":{"uid":"x"}}`); err == nil {
		t.Error("a ConfigMap read as a release")
	}
}

func TestOwnedDeployment_ControlledOnlyByTheReleasesRoot(t *testing.T) {
	deployments, err := ParseAppDeployments(`{"items":[{"metadata":{"name":"app","uid":"d-uid","creationTimestamp":"2026-12-27T10:00:00Z",
		"ownerReferences":[{"apiVersion":"v1","kind":"ConfigMap","name":"x","uid":"x-uid"},
		{"apiVersion":"runtime.getloopscale.com/v1","kind":"OwnershipRoot","name":"web-app","uid":"root-uid","controller":true}]}}]}`)
	if err != nil || len(deployments) != 1 {
		t.Fatalf("%v, %v", deployments, err)
	}
	d := deployments[0]
	root, err := ParseOwnershipRoot(`{"kind":"OwnershipRoot","metadata":{"uid":"root-uid"},"spec":{"releaseUID":"r-uid","revision":1}}`)
	if err != nil {
		t.Fatal(err)
	}
	release := OperatorRelease{UID: "r-uid"}
	if err := d.ControlledByRootOf(root, release); err != nil {
		t.Errorf("the release's root: %v", err)
	}
	if err := d.ControlledByRootOf(root, OperatorRelease{UID: "other"}); err == nil {
		t.Error("a root of another release passed")
	}
	if err := d.ControlledByRootOf(OwnershipRootRef{UID: "another", ReleaseUID: "r-uid"}, release); err == nil {
		t.Error("a root of another UID passed")
	}
	d.ControllerKind = "ReplicaSet"
	if err := d.ControlledByRootOf(root, release); err == nil {
		t.Error("a Deployment controlled by something else passed")
	}
}

func TestBarrierRecord_FencedByTheCurrentLeader(t *testing.T) {
	raw := `{"data":{"generation":"4","phase":"Open","namespaces":"[\"ns\"]",
		"resources":"[{\"group\":\"apps\",\"version\":\"v1\",\"resource\":\"deployments\"},{\"group\":\"\",\"version\":\"v1\",\"resource\":\"services\"}]"}}`
	record, err := ParseBarrierRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := record.FencedByLeader(4); err != nil {
		t.Errorf("a record of the current leader: %v", err)
	}
	if err := record.FencedByLeader(5); err == nil || !strings.Contains(err.Error(), "leader generation is 5") {
		t.Errorf("a record of an earlier leader: %v", err)
	}
	pending, err := ParseBarrierRecord(strings.Replace(raw, `"phase":"Open"`, `"phase":"Open","pending.a1":"{}"`, 1))
	if err != nil {
		t.Fatal(err)
	}
	if err := pending.FencedByLeader(4); err == nil || !strings.Contains(err.Error(), "[a1]") {
		t.Errorf("a pending write: %v", err)
	}
	empty, err := ParseBarrierRecord(`{"data":{"generation":"4","phase":"Open","resources":"[]"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if err := empty.FencedByLeader(4); err == nil {
		t.Error("a record with no Deployment write passed")
	}
	if g, err := ParseLeaderGeneration(`{"data":{"generation":"4"}}`); err != nil || g != 4 {
		t.Errorf("leader generation %d, %v", g, err)
	}
	if _, err := ParseLeaderGeneration(`{"data":{}}`); err == nil {
		t.Error("a ConfigMap without a generation read as one")
	}
}

// The Services of an instance are those its OwnershipRoot controls; another root's, or an
// owner that is not the controller, do not count.
func TestServicesControlledByReadsTheRootsServices(t *testing.T) {
	got, err := ServicesControlledBy(`{"items":[
	 {"metadata":{"name":"app-a","ownerReferences":[{"kind":"OwnershipRoot","name":"root-r1","controller":true}]}},
	 {"metadata":{"name":"app-b","ownerReferences":[{"kind":"OwnershipRoot","name":"root-r2","controller":true}]}},
	 {"metadata":{"name":"app-c","ownerReferences":[{"kind":"OwnershipRoot","name":"root-r1"}]}},
	 {"metadata":{"name":"app-d"}}]}`, "root-r1")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"app-a"}) {
		t.Fatalf("services %v, want app-a alone", got)
	}
	if _, err := ServicesControlledBy("not json", "root-r1"); err == nil {
		t.Error("a list that is not JSON read as one")
	}
}

// A route on the preview entry point alone that leads to a retired Service is named; a stable
// route that leads to it, a preview route to another Service, and a route on preview with
// another entry point beside it are not twins of the retired instance.
func TestPreviewRoutesToFindsTheTwinsThatNameARetiredService(t *testing.T) {
	raw := `{"items":[
	 {"metadata":{"name":"app-p-1a2b3c4d"},"spec":{"entryPoints":["preview"],"routes":[{"services":[{"name":"app-old"}]}]}},
	 {"metadata":{"name":"app"},"spec":{"entryPoints":["websecure"],"routes":[{"services":[{"name":"app-old"}]}]}},
	 {"metadata":{"name":"app-p-5e6f7a8b"},"spec":{"entryPoints":["preview"],"routes":[{"services":[{"name":"app-new"}]}]}},
	 {"metadata":{"name":"odd"},"spec":{"entryPoints":["preview","websecure"],"routes":[{"services":[{"name":"app-old"}]}]}}]}`
	got, err := PreviewRoutesTo(raw, []string{"app-old"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"app-p-1a2b3c4d -> app-old"}) {
		t.Fatalf("twins %v, want app-p-1a2b3c4d alone", got)
	}
	if got, _ := PreviewRoutesTo(raw, nil); len(got) != 0 {
		t.Errorf("no retired Service named twins %v", got)
	}
}

// fakeAppWatch answers the lists and watches of WatchAppRefusals: lists by path prefix, and
// each start of a watch of a resource with the next of its streams. It records every path.
type fakeAppWatch struct {
	mu      sync.Mutex
	lists   map[string]string
	streams map[string][]string
	paths   []string
}

func (f *fakeAppWatch) resource(path string) string {
	if strings.HasPrefix(path, "/apis/apps/v1/replicasets") {
		return "replicasets"
	}
	return "pods"
}

func (f *fakeAppWatch) kubectl(_ context.Context, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := args[len(args)-1]
	f.paths = append(f.paths, path)
	return f.lists[f.resource(path)], nil
}

func (f *fakeAppWatch) stream(_ context.Context, args ...string) (io.ReadCloser, func() error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := args[len(args)-1]
	f.paths = append(f.paths, path)
	r := f.resource(path)
	if len(f.streams[r]) == 0 {
		return io.NopCloser(strings.NewReader("")), func() error { return nil }, nil
	}
	next := f.streams[r][0]
	f.streams[r] = f.streams[r][1:]
	return io.NopCloser(strings.NewReader(next)), func() error { return nil }, nil
}

const emptyList = `{"metadata":{"resourceVersion":"100"},"items":[]}`

func refusalsAfter(t *testing.T, f *fakeAppWatch, namespace string, wait time.Duration) ([]string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	w := WatchAppRefusals(ctx, f.kubectl, f.stream, "cell-1", "probe")
	time.Sleep(wait)
	return w.Refusals(namespace)
}

// A ReplicaSet whose pods the signature policy refused, and a pod whose image did not pull,
// count once each even after they recover: the watch reads the objects' own status, which
// the API server keeps, and not the Events the controllers may drop (#1962). Another
// namespace's refusals do not count.
func TestAppRefusalsKeepARefusalTheObjectRecoveredFrom(t *testing.T) {
	f := &fakeAppWatch{
		lists: map[string]string{"pods": emptyList, "replicasets": emptyList},
		streams: map[string][]string{
			"replicasets": {`{"type":"ADDED","object":{"metadata":{"namespace":"ns","name":"app-1","resourceVersion":"101"},"status":{}}}
{"type":"MODIFIED","object":{"metadata":{"namespace":"ns","name":"app-1","resourceVersion":"102"},"status":{"conditions":[{"type":"ReplicaFailure","status":"True","reason":"FailedCreate","message":"admission webhook policy.sigstore.dev denied the request"}]}}}
{"type":"MODIFIED","object":{"metadata":{"namespace":"ns","name":"app-1","resourceVersion":"103"},"status":{"conditions":[]}}}
{"type":"MODIFIED","object":{"metadata":{"namespace":"other","name":"app-9","resourceVersion":"104"},"status":{"conditions":[{"type":"ReplicaFailure","status":"True","reason":"FailedCreate","message":"x"}]}}}`},
			"pods": {`{"type":"ADDED","object":{"metadata":{"namespace":"ns","name":"app-1-x","resourceVersion":"105"},"status":{"containerStatuses":[{"name":"app","state":{"waiting":{"reason":"ContainerCreating"}}}]}}}
{"type":"MODIFIED","object":{"metadata":{"namespace":"ns","name":"app-1-x","resourceVersion":"106"},"status":{"containerStatuses":[{"name":"app","state":{"waiting":{"reason":"ErrImagePull","message":"401 Unauthorized"}}}]}}}
{"type":"MODIFIED","object":{"metadata":{"namespace":"ns","name":"app-1-x","resourceVersion":"107"},"status":{"containerStatuses":[{"name":"app","state":{"waiting":{"reason":"ErrImagePull","message":"401 Unauthorized"}}}]}}}
{"type":"MODIFIED","object":{"metadata":{"namespace":"ns","name":"app-1-x","resourceVersion":"108"},"status":{"containerStatuses":[{"name":"app","state":{"running":{}}}]}}}`},
		},
	}
	got, err := refusalsAfter(t, f, "ns", 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !strings.Contains(strings.Join(got, "\n"), "ReplicaSet ns/app-1: FailedCreate") ||
		!strings.Contains(strings.Join(got, "\n"), "Pod ns/app-1-x container app: ErrImagePull") {
		t.Fatalf("refusals %q, want the ReplicaSet's FailedCreate and the pod's ErrImagePull", got)
	}
}

// A pod of the app that already waits on its image when the watch starts counts too.
func TestAppRefusalsReadTheObjectsListedAtTheStart(t *testing.T) {
	f := &fakeAppWatch{lists: map[string]string{
		"pods":        `{"metadata":{"resourceVersion":"100"},"items":[{"metadata":{"namespace":"ns","name":"p"},"status":{"initContainerStatuses":[{"name":"init","state":{"waiting":{"reason":"ImagePullBackOff"}}}]}}]}`,
		"replicasets": emptyList,
	}}
	got, err := refusalsAfter(t, f, "ns", 300*time.Millisecond)
	if err != nil || len(got) != 1 || !strings.Contains(got[0], "Pod ns/p container init: ImagePullBackOff") {
		t.Fatalf("refusals %q, %v", got, err)
	}
}

// A watch the server closes resumes from the last version it read, so nothing written in
// between is missed; history the server no longer has makes the answer an error, since a
// refusal could have been written in the gap.
func TestAppRefusalsResumeFromTheLastVersionOrFail(t *testing.T) {
	f := &fakeAppWatch{
		lists: map[string]string{"pods": emptyList, "replicasets": emptyList},
		streams: map[string][]string{
			"pods": {`{"type":"BOOKMARK","object":{"metadata":{"resourceVersion":"150"}}}`, ""},
		},
	}
	// The watch starts again a pause after the server closes it.
	if got, err := refusalsAfter(t, f, "ns", watchRestartPause+500*time.Millisecond); err != nil || len(got) != 0 {
		t.Fatalf("a clean watch gave %q, %v", got, err)
	}
	var watches []string
	for _, p := range f.paths {
		if strings.HasPrefix(p, "/api/v1/pods?") && strings.Contains(p, "watch=1") {
			watches = append(watches, p)
		}
	}
	if len(watches) < 2 || !strings.Contains(watches[0], "resourceVersion=100") || !strings.Contains(watches[1], "resourceVersion=150") {
		t.Fatalf("pod watches %q, want the first from the list's version 100 and the next from the bookmark's 150", watches)
	}
	if !strings.Contains(watches[0], "labelSelector="+url.QueryEscape(appNameLabel+"=probe")) {
		t.Errorf("watch %s does not select the app", watches[0])
	}

	gone := &fakeAppWatch{
		lists:   map[string]string{"pods": emptyList, "replicasets": emptyList},
		streams: map[string][]string{"replicasets": {`{"type":"ERROR","object":{"kind":"Status","code":410,"message":"too old resource version"}}`}},
	}
	if _, err := refusalsAfter(t, gone, "ns", 300*time.Millisecond); err == nil || !strings.Contains(err.Error(), "too old resource version") {
		t.Fatalf("a watch whose history is gone gave %v, want an error", err)
	}
}

// On a cell with a delivery identity, OpenBao and the cell gateway are Services with no
// selector, at the other clusters' nodes: the targets are their addresses and those nodes.
func TestPlatformTargetsOfACell_AreTheServicesAndTheNodesTheyPointAt(t *testing.T) {
	kubectl := func(_ context.Context, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "-n secrets-system get service openbao"):
			return "10.100.0.7 8200", nil
		case strings.Contains(joined, "-n secrets-system get endpointslices"):
			return "30200 10.40.0.9 10.40.0.10\n", nil
		case strings.Contains(joined, "-n loop-runtime-system get service loop-runtime-cell-gateway"):
			return "10.100.0.8 8443", nil
		case strings.Contains(joined, "-n loop-runtime-system get endpointslices"):
			return "30843 10.40.1.5\n", nil
		}
		t.Fatalf("unexpected kubectl %s", joined)
		return "", nil
	}
	got, err := PlatformTargetsOfCell(context.Background(), kubectl, "cell-1", true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"OpenBao's Service 10.100.0.7:8200", "OpenBao at 10.40.0.9:30200", "OpenBao at 10.40.0.10:30200",
		"the cell gateway's Service 10.100.0.8:8443", "the cell gateway at 10.40.1.5:30843"}
	var names []string
	for _, target := range got {
		names = append(names, fmt.Sprintf("%s %s:%d", target.What, target.Host, target.Port))
	}
	if strings.Join(names, ", ") != strings.Join(want, ", ") {
		t.Errorf("targets\n%v\nwant\n%v", names, want)
	}
}

// A cell that delivers by operator fails without either Service: the dials would prove
// nothing.
func TestPlatformTargetsOfACell_FailsWhenAnOperatorCellLacksOne(t *testing.T) {
	kubectl := func(_ context.Context, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "get service openbao"):
			return "10.100.0.7 8200", nil
		case strings.Contains(joined, "-n secrets-system get endpointslices"):
			return "30200 10.40.0.9\n", nil
		}
		return "", nil
	}
	if _, err := PlatformTargetsOfCell(context.Background(), kubectl, "cell-1", true); err == nil || !strings.Contains(err.Error(), CellGatewayService) {
		t.Errorf("PlatformTargetsOfCell = %v, want an error naming %s", err, CellGatewayService)
	}
	if got, err := PlatformTargetsOfCell(context.Background(), kubectl, "cell-0", false); err != nil || len(got) != 2 {
		t.Errorf("a cell that does not have to have them: %v, %v", got, err)
	}
}

// The proxy passes every request on and records the build submission with its key, body and
// answer, never the token; the repetition sends the same body and key.
func TestRecordingProxy_RecordsTheSubmissionAndRepeatsIt(t *testing.T) {
	var seen []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, fmt.Sprintf("%s %s key=%s auth=%s body=%s", r.Method, r.URL.Path, r.Header.Get("Idempotency-Key"), r.Header.Get("Authorization"), body))
		if r.URL.Path == "/engine/api/v1/builds" {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"build_id":"b-1"}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer upstream.Close()
	proxy, err := StartRecordingProxy(upstream.URL+"/engine", IsBuildSubmission)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Close(context.Background()) }()

	for _, req := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/projects", ""},
		{http.MethodPost, "/api/v1/builds", `{"project_id":"web"}`},
	} {
		r, _ := http.NewRequest(req.method, proxy.URL+req.path, strings.NewReader(req.body))
		r.Header.Set("Authorization", "Bearer t0ken")
		r.Header.Set("Idempotency-Key", "k-1")
		r.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		answer, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if req.path == "/api/v1/builds" && string(answer) != `{"build_id":"b-1"}` {
			t.Errorf("the client got %q through the proxy", answer)
		}
	}
	recorded := proxy.Recorded()
	if len(recorded) != 1 {
		t.Fatalf("recorded %+v, want the submission alone", recorded)
	}
	r := recorded[0]
	if r.Path != "/api/v1/builds" || r.IdempotencyKey != "k-1" || string(r.Body) != `{"project_id":"web"}` || r.Status != http.StatusAccepted {
		t.Errorf("recorded %+v", r)
	}
	if strings.Contains(fmt.Sprintf("%+v", r), "t0ken") {
		t.Error("the proxy recorded the token")
	}
	if id, err := SubmittedBuildID(r.Answer); err != nil || id != "b-1" {
		t.Errorf("build %q, %v", id, err)
	}

	engine := &Engine{base: upstream.URL + "/engine", token: "t0ken", client: http.DefaultClient}
	status, answer, err := engine.Repeat(context.Background(), r)
	if err != nil || status != http.StatusAccepted || string(answer) != `{"build_id":"b-1"}` {
		t.Errorf("repeat: %d %q %v", status, answer, err)
	}
	if want := `POST /engine/api/v1/builds key=k-1 auth=Bearer t0ken body={"project_id":"web"}`; seen[len(seen)-1] != want {
		t.Errorf("the repetition sent %q, want %q", seen[len(seen)-1], want)
	}
}

// A journey can never ask the API for an environment it refuses to create: the engine applies
// the API's own rule (domain.ReservedEnvironmentName) and sends nothing, so the unit tests see
// what staging would answer. A name the API accepts reaches it.
func TestEngineNeverAsksForAnEnvironmentTheAPIReserves(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"name":"staging"}`)
	}))
	defer srv.Close()
	engine := &Engine{base: srv.URL, token: "token", client: srv.Client()}

	err := engine.json(context.Background(), http.MethodPost, "/api/v1/environments", nil,
		map[string]string{"name": domain.DefaultPermanentEnv, "project": "operator-deploy"}, nil)
	if err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Errorf("creating %q: %v, want a refusal that names the reserved name", domain.DefaultPermanentEnv, err)
	}
	if requests != 0 {
		t.Errorf("the engine sent %d requests for a reserved name", requests)
	}
	if err := engine.json(context.Background(), http.MethodPost, "/api/v1/environments", nil,
		map[string]string{"name": "staging", "project": "operator-deploy"}, nil); err != nil || requests != 1 {
		t.Errorf("creating staging: %v after %d requests, want it sent once", err, requests)
	}
}

// Step 1 reads the environment the project's bootstrap registered from the delivery record
// the API wrote on the Tenant: its UUID and its cell, and nothing for an entry the API created
// on the GitOps path.
func TestParseTenantDeliveryEnvironment(t *testing.T) {
	tenant := `{"spec":{"environments":[
	  {"name":"production","project":"other","delivery":{"identity":{"environmentUID":"11111111-1111-4111-8111-111111111111"},"cellID":"cell-1"}},
	  {"name":"preview","project":"operator-deploy","delivery":{"identity":{"environmentUID":"22222222-2222-4222-8222-222222222222"},"cellID":"cell-1"}},
	  {"name":"production","project":"operator-deploy","delivery":{"identity":{"tenantID":"tn-1","projectID":"operator-deploy","environmentUID":"` + testEnvironmentUID + `"},"cellID":"cell-1","placementEpoch":1}},
	  {"name":"gitops","project":"operator-deploy"}]}}`
	got, err := ParseTenantDeliveryEnvironment(tenant, "operator-deploy", "production")
	if err != nil {
		t.Fatal(err)
	}
	if got.UID != testEnvironmentUID || got.CellID != "cell-1" {
		t.Errorf("delivery environment %+v", got)
	}
	if _, err := ParseTenantDeliveryEnvironment(tenant, "operator-deploy", "gitops"); err == nil {
		t.Error("an entry with no delivery record passed")
	}
	if _, err := ParseTenantDeliveryEnvironment(tenant, "operator-deploy", "staging"); err == nil {
		t.Error("an environment the Tenant does not list passed")
	}
	if _, err := ParseTenantDeliveryEnvironment(`{"spec":`, "operator-deploy", "production"); err == nil {
		t.Error("a Tenant that is not JSON passed")
	}
}

// A failed clean up names every failure where the validate group's output keeps it: Ginkgo
// shows an AfterAll failure that follows a failed step only with -vv, so the message alone
// is lost.
func TestReportCleanupFailures_WritesEveryFailure(t *testing.T) {
	var out strings.Builder
	err := ReportCleanupFailures(&out, "cell-operator-deploy", []error{errors.New("stop the recording proxy: boom"), errors.New("delete the identity i-1: 404")})
	if err == nil {
		t.Fatal("two failures gave no error")
	}
	for _, want := range []string{"cell-operator-deploy clean up: stop the recording proxy: boom\n", "cell-operator-deploy clean up: delete the identity i-1: 404\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report %q does not hold %q", out.String(), want)
		}
	}
	out.Reset()
	if err := ReportCleanupFailures(&out, "cell-operator-deploy", nil); err != nil || out.Len() != 0 {
		t.Errorf("no failure: %v, %q", err, out.String())
	}
}
