// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

// Package runnetkind holds the network tests of a workflow run's namespace, against a kind
// cluster whose CNI enforces NetworkPolicy egress (infra/tests/kind/run-network/install.sh,
// Calico). The operator kind cell runs kindnet, which enforces ingress only.
package runnetkind

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

const (
	// platformNamespace is where the run gate runs in a cell.
	platformNamespace = "loop-runtime-system"
	// runLabel marks what one run of these tests creates.
	runLabel = "runnetkind.runtime.getloopscale.com/run"
)

// The outcomes of a probe (backend -get).
const (
	answered      = iota // the GET got the status it wanted
	answeredOther        // the GET got an answer, with another status
	unreached            // the GET got no answer: refused, reset or timed out
)

var (
	scheme = runtime.NewScheme()
	admin  client.Client
	runID  string
)

func TestMain(m *testing.M) {
	code, err := run(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(code)
}

func run(m *testing.M) (int, error) {
	if os.Getenv("KIND_BACKEND_IMAGE") == "" {
		return 0, errors.New("KIND_BACKEND_IMAGE is not set: run infra/tests/kind/run-network/install.sh first")
	}
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return 0, err
	}
	cfg, err := config.GetConfig()
	if err != nil {
		return 0, fmt.Errorf("kubeconfig of the kind cluster: %w", err)
	}
	if admin, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return 0, err
	}
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return 0, err
	}
	runID = hex.EncodeToString(b)
	err = admin.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: platformNamespace}})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return 0, err
	}
	return m.Run(), nil
}

func backendImage(t *testing.T) string {
	t.Helper()
	return os.Getenv("KIND_BACKEND_IMAGE")
}

// readyPod waits until pod ns/name is ready and returns it.
func readyPod(t *testing.T, ns, name string) corev1.Pod {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		pod := &corev1.Pod{}
		if err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, pod); err != nil {
			t.Fatal(err)
		}
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue && pod.Status.PodIP != "" {
				return *pod
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("pod %s/%s is not ready within 2 minutes", ns, name)
		}
		time.Sleep(time.Second)
	}
}

// requireEgressEnforced fails the test unless the cluster's CNI refuses what an egress
// deny-all refuses: a target that answers a namespace without policies must stop answering
// once the source namespace denies all egress. Without it a run's policies would look like
// they hold on a CNI that never applies them.
func requireEgressEnforced(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	src, dst := "egress-src-"+runID, "egress-dst-"+runID
	for _, name := range []string{src, dst} {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{runLabel: runID}}}
		if err := admin.Create(ctx, ns); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Delete(context.Background(), ns) })
	}
	target := netPod(dst, "target", map[string]string{runLabel: runID}, 8080, "", nil, backendImage(t))
	if err := admin.Create(ctx, target); err != nil {
		t.Fatal(err)
	}
	url := "http://" + net.JoinHostPort(readyPod(t, dst, "target").Status.PodIP, "8080") + "/"
	if got := reach(t, src, "egress-open", url, nil); got != answered {
		t.Fatalf("egress control: the target does not answer a namespace without policies (outcome %d)", got)
	}
	deny := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: src, Name: "egress-deny-all"},
		Spec:       networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}},
	}
	if err := admin.Create(ctx, deny); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		if reach(t, src, fmt.Sprintf("egress-denied-%d", i), url, nil) == unreached {
			return
		}
		if i == 5 {
			t.Fatal("egress control: under an egress deny-all the source still reaches the target: this cluster's CNI does not enforce NetworkPolicy egress")
		}
		time.Sleep(5 * time.Second)
	}
}
