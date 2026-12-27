// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package rungate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	authenticationv1 "k8s.io/api/authentication/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// podUIDExtra and podNameExtra are the claims the API server adds to the user of a bound
// ServiceAccount token: the pod the token was issued to.
const (
	podUIDExtra  = "authentication.kubernetes.io/pod-uid"
	podNameExtra = "authentication.kubernetes.io/pod-name"
)

// Admitter is the API's start gate (cellapi.Client.AdmitRunPod).
type Admitter interface {
	AdmitRunPod(ctx context.Context, runID string, a cellapi.RunAdmission) (bool, error)
}

// TokenReviewer reviews a pod's token (the API server's TokenReview).
type TokenReviewer interface {
	Review(ctx context.Context, token string) (*authenticationv1.TokenReviewStatus, error)
}

// Server is the cell's run gate. It admits only the pod the token was issued to, a pod of
// the run's Job in the run's namespace, with the Job the run's WorkflowRun controls: the
// request names nothing but the run.
type Server struct {
	Reviewer TokenReviewer
	// Reader reads pods, Jobs and WorkflowRuns straight from the API server.
	Reader client.Reader
	API    Admitter
}

// Handler serves RouteAdmit.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(RouteAdmit, s.admit)
	return mux
}

// errNotARunPod is a caller that is not a pod of the run it names; it is answered 403.
var errNotARunPod = errors.New("the caller is not a pod of the run")

func (s *Server) admit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	runID := r.PathValue("id")
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		http.Error(w, "no bearer token", http.StatusUnauthorized)
		return
	}
	adm, err := s.identify(ctx, runID, token)
	switch {
	case errors.Is(err, errNotARunPod):
		log.FromContext(ctx).Info("refused", "run", runID, "reason", err.Error())
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	case err != nil:
		log.FromContext(ctx).Error(err, "cannot identify the caller", "run", runID)
		http.Error(w, "the run gate cannot identify the caller now", http.StatusServiceUnavailable)
		return
	}
	admitted, err := s.API.AdmitRunPod(ctx, runID, adm)
	if err != nil {
		var refusal *cellapi.RefusalError
		if errors.As(err, &refusal) && refusal.Code == cellapi.CodeRunNotFound {
			http.Error(w, "the API holds no such run for this cell", http.StatusForbidden)
			return
		}
		log.FromContext(ctx).Error(err, "the API did not answer the admission", "run", runID)
		http.Error(w, "the API cannot admit now", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(Admission{Admitted: admitted})
}

// identify finds the pod the token was issued to and checks it is a pod of a Job the run's
// WorkflowRun controls: the owner chain, by UID, is what ties the pod to the run.
func (s *Server) identify(ctx context.Context, runID, token string) (cellapi.RunAdmission, error) {
	status, err := s.Reviewer.Review(ctx, token)
	if err != nil {
		return cellapi.RunAdmission{}, fmt.Errorf("review the token: %w", err)
	}
	if !status.Authenticated || !contains(status.Audiences, Audience) {
		return cellapi.RunAdmission{}, fmt.Errorf("%w: the token is not valid for %s", errNotARunPod, Audience)
	}
	ns, ok := serviceAccountNamespace(status.User.Username)
	podUID, podName := one(status.User.Extra[podUIDExtra]), one(status.User.Extra[podNameExtra])
	if !ok || podUID == "" || podName == "" {
		return cellapi.RunAdmission{}, fmt.Errorf("%w: the token is not bound to a pod", errNotARunPod)
	}
	pod := &corev1.Pod{}
	if err := s.Reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: podName}, pod); err != nil {
		return cellapi.RunAdmission{}, notFoundIsRefusal(err, "the pod %s/%s", ns, podName)
	}
	if string(pod.UID) != podUID {
		return cellapi.RunAdmission{}, fmt.Errorf("%w: pod %s/%s is not the token's pod", errNotARunPod, ns, podName)
	}
	jobRef := metav1.GetControllerOf(pod)
	if jobRef == nil || jobRef.Kind != "Job" {
		return cellapi.RunAdmission{}, fmt.Errorf("%w: pod %s/%s is not controlled by a Job", errNotARunPod, ns, podName)
	}
	job := &batchv1.Job{}
	if err := s.Reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: jobRef.Name}, job); err != nil {
		return cellapi.RunAdmission{}, notFoundIsRefusal(err, "the Job %s/%s", ns, jobRef.Name)
	}
	if job.UID != jobRef.UID {
		return cellapi.RunAdmission{}, fmt.Errorf("%w: the Job at the run's name is not the pod's", errNotARunPod)
	}
	wr := &loopruntimev1.WorkflowRun{}
	if err := s.Reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: loopruntimev1.RunObjectName(runID)}, wr); err != nil {
		return cellapi.RunAdmission{}, notFoundIsRefusal(err, "the WorkflowRun of run %s", runID)
	}
	if owner := metav1.GetControllerOf(job); owner == nil || owner.UID != wr.UID || wr.Spec.RunID != runID {
		return cellapi.RunAdmission{}, fmt.Errorf("%w: the pod's Job is not controlled by the run's WorkflowRun", errNotARunPod)
	}
	return cellapi.RunAdmission{JobUID: string(job.UID), PodUID: podUID}, nil
}

func notFoundIsRefusal(err error, format string, args ...any) error {
	if client.IgnoreNotFound(err) == nil {
		return fmt.Errorf("%w: %s is gone", errNotARunPod, fmt.Sprintf(format, args...))
	}
	return fmt.Errorf("read %s: %w", fmt.Sprintf(format, args...), err)
}

func serviceAccountNamespace(username string) (string, bool) {
	parts := strings.Split(username, ":")
	if len(parts) != 4 || parts[0] != "system" || parts[1] != "serviceaccount" || parts[2] == "" {
		return "", false
	}
	return parts[2], true
}

func one(values authenticationv1.ExtraValue) string {
	if len(values) != 1 {
		return ""
	}
	return values[0]
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
