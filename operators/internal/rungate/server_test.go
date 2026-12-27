// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package rungate_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/rungate"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

const (
	runID = "5f0c9e3a-7a7e-4d4b-9a51-0c4f7c1f0d11"
	ns    = "shop-production-run"
)

// reviewer answers every token as the API server would for the pod it was issued to.
type reviewer struct {
	status authenticationv1.TokenReviewStatus
	err    error
}

func (r reviewer) Review(context.Context, string) (*authenticationv1.TokenReviewStatus, error) {
	return &r.status, r.err
}

func podToken(podName, podUID string) authenticationv1.TokenReviewStatus {
	return authenticationv1.TokenReviewStatus{
		Authenticated: true, Audiences: []string{rungate.Audience},
		User: authenticationv1.UserInfo{
			Username: "system:serviceaccount:" + ns + ":loop-runtime-run",
			Extra: map[string]authenticationv1.ExtraValue{
				"authentication.kubernetes.io/pod-name": {podName}, "authentication.kubernetes.io/pod-uid": {podUID},
			},
		},
	}
}

// api records the admissions the gate asks for.
type api struct {
	asked    []cellapi.RunAdmission
	admitted bool
	err      error
}

func (a *api) AdmitRunPod(_ context.Context, id string, adm cellapi.RunAdmission) (bool, error) {
	if id != runID {
		return false, errors.New("another run")
	}
	a.asked = append(a.asked, adm)
	return a.admitted, a.err
}

// cluster is a run: its WorkflowRun, the Job it controls, and a pod of that Job.
func cluster(t *testing.T) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, loopruntimev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	name := loopruntimev1.RunObjectName(runID)
	wr := &loopruntimev1.WorkflowRun{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: "wr-1"}, Spec: loopruntimev1.WorkflowRunSpec{RunID: runID}}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: "job-1", OwnerReferences: []metav1.OwnerReference{
		{APIVersion: "runtime.getloopscale.com/v1", Kind: "WorkflowRun", Name: name, UID: wr.UID, Controller: ptr.To(true)},
	}}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: ns, Name: name + "-abcde", UID: "pod-1", Labels: map[string]string{loopruntimev1.LabelRunID: runID},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: name, UID: job.UID, Controller: ptr.To(true)}},
	}}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(wr, job, pod).Build()
}

func ask(t *testing.T, s *rungate.Server, id, auth string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, rungate.AdmitPath(id), nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// The gate asks the API to admit the pod the token was issued to, under the Job that pod
// belongs to, and answers what the API decided.
func TestTheGateAdmitsTheTokensPodUnderItsJob(t *testing.T) {
	for _, decided := range []bool{true, false} {
		a := &api{admitted: decided}
		s := &rungate.Server{Reviewer: reviewer{status: podToken(loopruntimev1.RunObjectName(runID)+"-abcde", "pod-1")}, Reader: cluster(t), API: a}
		code, body := ask(t, s, runID, "Bearer t")
		var got rungate.Admission
		if code != http.StatusOK || json.Unmarshal([]byte(body), &got) != nil || got.Admitted != decided {
			t.Fatalf("answered %d %s, want the API's %v", code, body, decided)
		}
		if len(a.asked) != 1 || a.asked[0] != (cellapi.RunAdmission{JobUID: "job-1", PodUID: "pod-1"}) {
			t.Fatalf("asked the API %+v, want job-1 and pod-1", a.asked)
		}
	}
}

// The request names only the run: whatever the caller is not, the gate finds out and refuses
// before it asks the API.
func TestTheGateRefusesACallerThatIsNotAPodOfTheRun(t *testing.T) {
	pod := loopruntimev1.RunObjectName(runID) + "-abcde"
	other := podToken(pod, "pod-1")
	other.User.Username = "system:serviceaccount:another-namespace:loop-runtime-run"
	wrongAudience := podToken(pod, "pod-1")
	wrongAudience.Audiences = []string{"https://kubernetes.default.svc"}
	unbound := podToken(pod, "pod-1")
	delete(unbound.User.Extra, "authentication.kubernetes.io/pod-uid")
	for name, tc := range map[string]struct {
		status authenticationv1.TokenReviewStatus
		edit   func(context.Context, client.Client) error
		runID  string
		auth   string
		want   int
	}{
		"no token":                                  {status: podToken(pod, "pod-1"), auth: "-", want: http.StatusUnauthorized},
		"a token for another audience":              {status: wrongAudience, want: http.StatusForbidden},
		"a token bound to no pod":                   {status: unbound, want: http.StatusForbidden},
		"a token of a pod recreated under the name": {status: podToken(pod, "pod-0"), want: http.StatusForbidden},
		"a pod of another namespace":                {status: other, want: http.StatusForbidden},
		"another run's ID":                          {status: podToken(pod, "pod-1"), runID: "9a1f0c3e-1111-4222-8333-444455556666", want: http.StatusForbidden},
		"a Job the WorkflowRun does not control": {status: podToken(pod, "pod-1"), edit: func(ctx context.Context, c client.Client) error {
			job := &batchv1.Job{}
			if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: loopruntimev1.RunObjectName(runID)}, job); err != nil {
				return err
			}
			job.OwnerReferences = nil
			return c.Update(ctx, job)
		}, want: http.StatusForbidden},
		"a WorkflowRun gone": {status: podToken(pod, "pod-1"), edit: func(ctx context.Context, c client.Client) error {
			return c.Delete(ctx, &loopruntimev1.WorkflowRun{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: loopruntimev1.RunObjectName(runID)}})
		}, want: http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			c := cluster(t)
			if tc.edit != nil {
				if err := tc.edit(context.Background(), c); err != nil {
					t.Fatal(err)
				}
			}
			a := &api{admitted: true}
			s := &rungate.Server{Reviewer: reviewer{status: tc.status}, Reader: c, API: a}
			id, auth := tc.runID, tc.auth
			if id == "" {
				id = runID
			}
			if auth == "" {
				auth = "Bearer t"
			} else if auth == "-" {
				auth = ""
			}
			if code, body := ask(t, s, id, auth); code != tc.want || len(a.asked) != 0 {
				t.Fatalf("answered %d %s after asking the API %d times, want %d before asking", code, body, len(a.asked), tc.want)
			}
		})
	}
}

// When the gate cannot decide, it says so with 503, which the wrapper asks again after; a
// run the API does not hold for the cell is refused.
func TestTheGateAnswersUnavailableOnlyWhileItCannotDecide(t *testing.T) {
	pod := loopruntimev1.RunObjectName(runID) + "-abcde"
	s := &rungate.Server{Reviewer: reviewer{err: errors.New("the API server is unavailable")}, Reader: cluster(t), API: &api{}}
	if code, _ := ask(t, s, runID, "Bearer t"); code != http.StatusServiceUnavailable {
		t.Fatalf("a failed review answered %d, want 503", code)
	}
	s = &rungate.Server{Reviewer: reviewer{status: podToken(pod, "pod-1")}, Reader: cluster(t), API: &api{err: cellapi.ErrUnavailable}}
	if code, _ := ask(t, s, runID, "Bearer t"); code != http.StatusServiceUnavailable {
		t.Fatalf("an unavailable API answered %d, want 503", code)
	}
	s = &rungate.Server{Reviewer: reviewer{status: podToken(pod, "pod-1")}, Reader: cluster(t),
		API: &api{err: &cellapi.RefusalError{StatusCode: http.StatusNotFound, Code: cellapi.CodeRunNotFound}}}
	if code, body := ask(t, s, runID, "Bearer t"); code != http.StatusForbidden || !strings.Contains(body, "no such run") {
		t.Fatalf("a run the API does not hold answered %d %s, want 403", code, body)
	}
}
