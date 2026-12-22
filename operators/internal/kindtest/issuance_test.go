// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

var (
	certificates = schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}
	secrets      = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
)

// certificateNameKey is the annotation cert-manager writes on a Secret: the Certificate whose
// certificate the Secret holds.
const certificateNameKey = "cert-manager.io/certificate-name"

// certificate is a Certificate of the namespace's self-signed Issuer, written to secretName.
func certificate(ns, name, secretName string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cert-manager.io/v1",
		"kind":       "Certificate",
		"metadata":   map[string]any{"namespace": ns, "name": name},
		"spec": map[string]any{
			"secretName": secretName,
			"commonName": name + ".example",
			"dnsNames":   []any{name + ".example"},
			"issuerRef":  map[string]any{"name": "self-signed", "kind": "Issuer"},
			"privateKey": map[string]any{"rotationPolicy": "Always"},
		},
	}}
}

// issuingEnvironment opens an environment whose namespace has a self-signed Issuer, written by
// the operator, and returns the operator's writer for it.
func issuingEnvironment(t *testing.T, prefix string) (*barrier.Writer, string) {
	t.Helper()
	ctx := context.Background()
	env := prefix + "-" + runID
	ns, err := namespace(ctx, prefix, env)
	if err != nil {
		t.Fatal(err)
	}
	if err := writes().Open(ctx, env, 1, ns); err != nil {
		t.Fatal(err)
	}
	w := &barrier.Writer{Client: operatorClient(t), Dynamic: dyn, Record: writes(), Environment: env, Generation: 1}
	issuer := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cert-manager.io/v1",
		"kind":       "Issuer",
		"metadata":   map[string]any{"namespace": ns, "name": "self-signed"},
		"spec":       map[string]any{"selfSigned": map[string]any{}},
	}}
	if _, err := w.Create(ctx, issuer); err != nil {
		t.Fatalf("the Issuer: %v", err)
	}
	return w, ns
}

// issuedTo returns the Certificate a Secret holds the certificate of, "" while there is none.
func issuedTo(t *testing.T, ns, secret string) string {
	t.Helper()
	s := &corev1.Secret{}
	err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: secret}, s)
	if apierrors.IsNotFound(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Data[corev1.TLSCertKey]) == 0 {
		return ""
	}
	return s.Annotations[certificateNameKey]
}

// waitIssued waits until cert-manager has written the certificate of crt to secret.
func waitIssued(t *testing.T, ns, secret, crt string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for issuedTo(t, ns, secret) != crt {
		if time.Now().After(deadline) {
			t.Fatalf("cert-manager did not write the certificate of %s to Secret %s/%s within two minutes (it holds %q)", crt, ns, secret, issuedTo(t, ns, secret))
		}
		time.Sleep(time.Second)
	}
}

// renew asks cert-manager to issue a Certificate again, as cmctl renew does: the Issuing
// condition set on the Certificate's status.
func renew(t *testing.T, ns, name string) {
	t.Helper()
	ctx := context.Background()
	crt, err := dyn.Resource(certificates).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	conditions, _, _ := unstructured.NestedSlice(crt.Object, "status", "conditions")
	kept := []any{}
	for _, c := range conditions {
		if m, ok := c.(map[string]any); !ok || m["type"] != "Issuing" {
			kept = append(kept, c)
		}
	}
	kept = append(kept, map[string]any{
		"type": "Issuing", "status": "True", "reason": "ManuallyTriggered",
		"message":            "Certificate re-issuance manually triggered",
		"lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
	})
	if err := unstructured.SetNestedSlice(crt.Object, kept, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	if _, err := dyn.Resource(certificates).Namespace(ns).UpdateStatus(ctx, crt, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("renew %s: %v", name, err)
	}
}

// settle resolves the environment's pending writes, the operator's and cert-manager's, until
// none is left.
func settle(t *testing.T, w *barrier.Writer) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		open, err := w.ResolvePending(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(open) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("writes still pending after a minute: %+v", open)
		}
		time.Sleep(time.Second)
	}
}

// Certificate web of an environment holds Secret web. The operator then writes Certificate
// web-copy naming Secret web too, and asks cert-manager to issue it, which cert-manager does
// without looking for another Certificate of the Secret. The exclusive issuer policy refuses
// web-copy, so Secret web never holds another Certificate's certificate. The second name
// starts with the first, so a policy that matched the Secret by prefix would let it through.
func TestEachCertificateWritesItsOwnSecret(t *testing.T) {
	ctx := context.Background()
	w, ns := issuingEnvironment(t, "issuer")
	if _, err := w.Create(ctx, certificate(ns, "web", "web")); err != nil {
		t.Fatalf("Certificate web: %v", err)
	}
	waitIssued(t, ns, "web", "web")
	_, errCopy := w.Create(ctx, certificate(ns, "web-copy", "web"))
	if errCopy == nil {
		renew(t, ns, "web-copy")
		deadline := time.Now().Add(90 * time.Second)
		for time.Now().Before(deadline) {
			if got := issuedTo(t, ns, "web"); got != "web" && got != "" {
				t.Fatalf("Secret web was overwritten by Certificate %s, which names it too", got)
			}
			time.Sleep(time.Second)
		}
	}
	if !apierrors.IsInvalid(errCopy) || !strings.Contains(errCopy.Error(), exclusiveIssuer) {
		t.Fatalf("a Certificate naming the Secret of another was not refused by the exclusive issuer policy: %v", errCopy)
	}
	if got := issuedTo(t, ns, "web"); got != "web" {
		t.Fatalf("Secret web holds the certificate of %q", got)
	}
}

// The Certificate root tls-r1 holds Secret tls-r1; revision 2 replaces it with tls-r2, so
// tls-r1 can retire. Twice cert-manager is asked to renew tls-r1, and its write of a Secret
// that names tls-r1 as owner is held:
//
//   - after admission: the write is on the barrier's record, and the retirement of tls-r1
//     is not decided while it is pending;
//   - before admission: tls-r1 is retired and deleted, its dependents collected and the root
//     recorded Gone; the write then reaches the barrier, which refuses a dependent of a root
//     that is not live, so no Secret naming tls-r1 as owner is stored after tls-r1 is Gone.
func TestRenewalDuringRetirementNeverOutlivesItsRoot(t *testing.T) {
	ctx := context.Background()
	w, ns := issuingEnvironment(t, "renewal")
	env := w.Environment
	rs := &roots.Store{Writes: writes()}
	if err := rs.Open(ctx, env, ns); err != nil {
		t.Fatal(err)
	}
	uids := map[string]types.UID{}
	prepare := func(rev int64, content string) string {
		t.Helper()
		snapshot, fresh, err := rs.Prepare(ctx, env, 1, rev, []roots.Component{{Name: "tls", Content: content, GVR: certificates}})
		if err != nil {
			t.Fatal(err)
		}
		for _, root := range fresh {
			crt := certificate(ns, root.Name, root.Name)
			if _, err := w.Create(ctx, crt); err != nil {
				t.Fatalf("Certificate %s: %v", root.Name, err)
			}
			uids[root.Name] = crt.GetUID()
			if err := rs.Ready(ctx, env, root.Name, crt.GetUID()); err != nil {
				t.Fatal(err)
			}
		}
		if err := rs.Confirm(ctx, env, 1, rev); err != nil {
			t.Fatal(err)
		}
		name := snapshot["tls"]
		waitIssued(t, ns, name, name)
		return name
	}
	r1 := prepare(1, "a")
	prepare(2, "b")
	settle(t, w)

	// A renewal of tls-r1 admitted and held: its root is not retired while it is pending.
	held, release := secretHolds.arm(ns)
	defer release()
	renew(t, ns, r1)
	within(t, "cert-manager's Secret write for the renewal of "+r1, 2*time.Minute, held)
	req := secretHolds.last()
	if !namesOwner(req.Owners, uids[r1]) || req.UID == "" {
		t.Fatalf("the held %s of Secret %s does not name %s as owner, or has no UID: %+v", req.Operation, req.Name, r1, req)
	}
	dependent, err := dependentPending(ctx, env, req.UID, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rs.PlanRetire(ctx, env, 1, r1)
	release()
	if !errors.Is(err, roots.ErrNotRetirable) {
		t.Fatalf("the retirement of %s was decided while write %s of its dependent %s was pending: %v", r1, dependent.ID, dependent.Name, err)
	}
	waitRenewed(t, w, ns, r1)

	// A renewal of tls-r1 held before admission while tls-r1 retires and goes.
	early, releaseEarly := earlyHolds.arm(ns)
	defer releaseEarly()
	renew(t, ns, r1)
	within(t, "cert-manager's Secret write for the second renewal of "+r1, 2*time.Minute, early)
	req = earlyHolds.last()
	if !namesOwner(req.Owners, uids[r1]) || req.Marker == "" {
		t.Fatalf("the held %s of Secret %s does not name %s as owner, or is not marked: %+v", req.Operation, req.Name, r1, req)
	}
	plan, err := rs.PlanRetire(ctx, env, 1, r1)
	if err != nil {
		t.Fatalf("the retirement of %s: %v", r1, err)
	}
	if err := rs.CommitRetire(ctx, plan); err != nil {
		t.Fatalf("the retirement of %s: %v", r1, err)
	}
	// The barrier's answer to the held request itself, which the hold point marked.
	decided := decisions.expect(req.Marker)
	deleteRoot(t, w, rs, r1, 20*time.Second)
	releaseEarly()
	var d decision
	select {
	case d = <-decided:
	case <-time.After(time.Minute):
		t.Fatalf("the barrier never answered cert-manager's held write naming %s", r1)
	}
	if !namesOwner(d.Owners, uids[r1]) {
		t.Fatalf("the marked write %s of Secret %s no longer names %s: %+v", d.Operation, d.Name, r1, d.Owners)
	}
	if d.Allowed {
		t.Fatalf("the barrier admitted cert-manager's %s of Secret %s naming the gone root %s as owner", d.Operation, d.Name, r1)
	}
	if !strings.Contains(d.Message, roots.ErrOwnerNotLive.Error()) {
		t.Fatalf("the barrier refused the write naming %s for another reason: %s", r1, d.Message)
	}
	// A refusal at admission stores nothing: no Secret names the gone root.
	list, err := dyn.Resource(secrets).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, obj := range list.Items {
		if namesOwner(obj.GetOwnerReferences(), uids[r1]) {
			t.Fatalf("Secret %s names the gone root %s as owner", obj.GetName(), r1)
		}
	}
}

func namesOwner(refs []metav1.OwnerReference, uid types.UID) bool {
	for _, ref := range refs {
		if ref.UID == uid {
			return true
		}
	}
	return false
}

// dependentPending waits until the barrier's record holds cert-manager's pending write of the
// object with UID uid, the request a validating hold point holds.
func dependentPending(ctx context.Context, env string, uid types.UID, wait time.Duration) (barrier.Attempt, error) {
	deadline := time.Now().Add(wait)
	for {
		r, err := writes().Get(ctx, env)
		if err != nil {
			return barrier.Attempt{}, err
		}
		for _, id := range r.PendingIDs() {
			if a := r.Pending[id]; a.Controller && a.UID == uid {
				return a, nil
			}
		}
		if time.Now().After(deadline) {
			return barrier.Attempt{}, fmt.Errorf("the barrier never put cert-manager's write of the object %s on record", uid)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// waitRenewed waits until cert-manager's writes for a renewal have ended and the Secret holds
// the Certificate's certificate again.
func waitRenewed(t *testing.T, w *barrier.Writer, ns, name string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		crt, err := dyn.Resource(certificates).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		issuing := false
		conditions, _, _ := unstructured.NestedSlice(crt.Object, "status", "conditions")
		for _, c := range conditions {
			if m, ok := c.(map[string]any); ok && m["type"] == "Issuing" && m["status"] == "True" {
				issuing = true
			}
		}
		if !issuing && issuedTo(t, ns, name) == name {
			settle(t, w)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the renewal of %s did not end within two minutes", name)
		}
		time.Sleep(time.Second)
	}
}

// deleteRoot deletes a retiring root until it is recorded Gone, resolving the environment's
// pending writes on the way, as the operator does.
func deleteRoot(t *testing.T, w *barrier.Writer, rs *roots.Store, name string, wait time.Duration) {
	t.Helper()
	ctx := context.Background()
	d := &roots.Deleter{Store: rs, Dynamic: dyn, Dependents: verifier()}
	deadline := time.Now().Add(wait)
	for {
		if _, err := w.ResolvePending(ctx); err != nil {
			t.Fatal(err)
		}
		st, err := d.Delete(ctx, w.Environment, name)
		if err != nil && !errors.Is(err, roots.ErrStaleDecision) && !errors.Is(err, roots.ErrChanged) {
			t.Fatalf("delete %s: %v", name, err)
		}
		if st == roots.StateGone {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is %s, not Gone, after %s", name, st, wait)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
