// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// CleanupLabel marks a namespace the operator created again only to delete it (#1202): a
// namespace of an environment that went without its release on record, and under whose name
// the API server still holds what was stored after it went (the hold among them, with its
// finalizer, which no update can remove while the namespace is gone). Its value is the
// environment. It is set at creation, never changed, and the namespace never carries
// EnvironmentLabel: nothing reopens the environment over it, and the exclusion webhook
// refuses every write in it but a DELETE and the release of the hold.
const CleanupLabel = "barrier.runtime.getloopscale.com/cleanup"

// CleanupWebhookName is the name the cleanup admission is registered under.
const CleanupWebhookName = "cleanup.barrier.runtime.getloopscale.com"

// CleanupAuditAnnotation is the audit annotation by which the cleanup admission names the
// attempt of a namespace CREATE it put on record: the API server prefixes the key with the
// name of the webhook that set it.
const CleanupAuditAnnotation = "namespaces." + CleanupWebhookName + "/" + auditAnnotationKey

// SystemCreators are the users that create objects in every new namespace, with no owner: the
// service account controller (the ServiceAccount "default") and the root CA publisher (the
// ConfigMap "kube-root-ca.crt"), each as its own ServiceAccount when the
// controller manager runs with --use-service-account-credentials, or as the controller
// manager itself when it does not. The kind cell measures that no other user creates in a new
// namespace (kindtest TestOnlyTheSystemCreatorsWriteInANewNamespace). The garbage collector
// never deletes what they create, so the barrier puts their CREATEs in an environment's
// namespace on record (WebhookConfig.System, SystemWebhook).
var SystemCreators = []string{
	"system:serviceaccount:kube-system:service-account-controller",
	"system:serviceaccount:kube-system:root-ca-cert-publisher",
	"system:kube-controller-manager",
}

// CleanupAdmission decides four things (CleanupWebhooks registers it for each):
//   - the operator's CREATE and DELETE of namespaces: only a namespace marked with
//     CleanupLabel, never with EnvironmentLabel, whose name is marked for cleanup on the
//     drained record of its environment;
//   - every UPDATE of a namespace: CleanupLabel is never added nor removed nor changed, so a
//     namespace carries it only from the operator's CREATE, and EnvironmentLabel is never
//     added to one marked with it;
//   - every CREATE in a namespace marked with CleanupLabel, by anyone, SystemCreators among
//     them: refused. Events are not sent here;
//   - every UPDATE of an object in such a namespace: refused, but one that only removes
//     finalizers (the release of the hold, the garbage collector's). A write through a
//     subresource is refused only when it adds a finalizer: the status writes of what was
//     left there must pass. A DELETE is not sent here.
//
// The API server picks the namespaces a registration's namespaceSelector matches from its
// namespace cache, separately for each registration, and that cache can still hold the
// namespace gone before when the operator creates the name again (#1249, #1298). So the
// CREATEs are sent here by a registration that reads no label of the namespace, and every
// write is decided on the namespace as Namespaces reads it from the API server.
type CleanupAdmission struct {
	Operator string
	Record   *Store
	// Namespaces reads namespaces from the API server, never from a cache.
	Namespaces client.Reader
	// Refused, if set, is told of each write refused in a namespace marked for cleanup: a
	// refusal of SystemCreators shows as a new namespace's ServiceAccount or CA late. A write
	// refused because its namespace could not be read is logged, not told; a webhook the API
	// server could not reach refuses without this handler seeing the request at all, and shows
	// only in the API server's admission metrics and the audit log.
	Refused func(user, namespace string)
}

// retiring answers the operator's DELETE of a namespace with the environment's label: the
// cell's deletion of an environment (package envdeletion, which the cell's retirement runs),
// the only one that sends it. It is admitted only for the namespace of the name and UID the
// operator put on record (MarkDeleting) once the record was Closing and drained, and only
// while it still is: from then on the barrier admits no write for the environment, and every
// write admitted before has ended. A namespace created again under the name has another UID
// and is refused. A Deleted record admits no DELETE: its proof saw every namespace of the
// environment gone, so any namespace with its label is a new one, and the retirement sends
// none then.
//
// The record is read through Record, which barrierserver gives the API server's reader, not
// a cache. A stale read would still be safe: the phases only move forward (Open, Closing,
// Deleted; no path writes Open over a record, and the operator may not delete one), and a
// record's Deleting list only grows while it is Closing, so an older record admits less.
func (a CleanupAdmission) retiring(ctx context.Context, req *admissionv1.AdmissionRequest, environment string, uid types.UID) *admissionv1.AdmissionResponse {
	r, err := a.Record.Get(ctx, environment)
	if err != nil {
		return deny(req, fmt.Sprintf("the operator deletes a namespace of %s only on its record: %v", environment, err))
	}
	if !slices.Contains(r.Namespaces, req.Name) {
		return deny(req, fmt.Sprintf("namespace %s is not on the record of %s", req.Name, environment))
	}
	if !r.Drained() {
		return deny(req, fmt.Sprintf("the record of %s is %s with %d pending: the operator deletes its namespaces only while it is closed and drained", environment, r.Phase, len(r.Pending)))
	}
	if marked, ok := r.DeletingUID(req.Name); !ok || marked != uid {
		return deny(req, fmt.Sprintf("the record of %s has no deletion of namespace %s of UID %s (on record: %q)", environment, req.Name, uid, marked))
	}
	return &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}
}

// Decide answers one admission request.
func (a CleanupAdmission) Decide(ctx context.Context, req *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	allow := &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}
	if req.Resource.Group != "" || req.Resource.Resource != "namespaces" {
		if req.Operation == admissionv1.Update && releasesOnly(req) {
			return allow
		}
		// A write through a subresource is refused only when it adds a finalizer. The
		// finalizers registration also sends some that add none, past its exact bound.
		if req.Operation == admissionv1.Update && req.SubResource != "" && !addsFinalizer(req) {
			return allow
		}
		ns := &corev1.Namespace{}
		if err := a.Namespaces.Get(ctx, client.ObjectKey{Name: req.Namespace}, ns); err != nil {
			log.FromContext(ctx).Error(err, "refused a write whose namespace could not be read",
				"user", req.UserInfo.Username, "namespace", req.Namespace, "resource", req.Resource.Resource, "name", req.Name)
			return deny(req, fmt.Sprintf("read namespace %s: %v", req.Namespace, err))
		}
		if _, marked := ns.Labels[CleanupLabel]; !marked {
			return allow
		}
		log.FromContext(ctx).Info("refused a write in a namespace created again for cleanup",
			"user", req.UserInfo.Username, "namespace", req.Namespace, "resource", req.Resource.Resource, "name", req.Name)
		if a.Refused != nil {
			a.Refused(req.UserInfo.Username, req.Namespace)
		}
		return deny(req, fmt.Sprintf("namespace %s was created again for cleanup only: nothing is written in it but the removal of finalizers", req.Namespace))
	}
	if req.Operation == admissionv1.Update {
		return decideCleanupLabel(req)
	}
	if req.UserInfo.Username != a.Operator || req.SubResource != "" {
		return allow
	}
	raw := req.Object.Raw
	switch req.Operation {
	case admissionv1.Create:
	case admissionv1.Delete:
		raw = req.OldObject.Raw
	default:
		return &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}
	}
	var ns struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &ns); err != nil {
		return deny(req, fmt.Sprintf("the namespace is unreadable: %v", err))
	}
	if env, ok := ns.Metadata.Labels[EnvironmentLabel]; ok {
		if req.Operation == admissionv1.Delete {
			return a.retiring(ctx, req, env, ns.Metadata.UID)
		}
		return deny(req, fmt.Sprintf("the operator never creates a namespace with %s", EnvironmentLabel))
	}
	environment := ns.Metadata.Labels[CleanupLabel]
	if environment == "" {
		return deny(req, fmt.Sprintf("the operator creates and deletes only namespaces with %s", CleanupLabel))
	}
	if req.Operation == admissionv1.Create && (req.DryRun == nil || !*req.DryRun) {
		// On record, in the update that checks the record: an admitted CREATE can be stored
		// at any later time, so the record stays undrained until it ends (#1236).
		attempt, err := AttemptOf(req)
		if err != nil {
			return deny(req, err.Error())
		}
		// A namespace's request carries its own name as its namespace; the object is
		// cluster-scoped, and is read back as one.
		attempt.Namespace = ""
		if attempt.Name != req.Name {
			return deny(req, fmt.Sprintf("the request names %s and its object %s", req.Name, attempt.Name))
		}
		if err := a.Record.AdmitCleanup(ctx, environment, attempt); err != nil {
			return deny(req, err.Error())
		}
		// The audit event then names the attempt, for when its answer is lost and the
		// namespace is gone before a read can end it.
		allow.AuditAnnotations = map[string]string{auditAnnotationKey: attempt.ID}
		return allow
	}
	r, err := a.Record.Get(ctx, environment)
	if err != nil {
		return deny(req, fmt.Sprintf("read the record of %s: %v", environment, err))
	}
	if err := r.cleanable(environment, req.Name); err != nil {
		return deny(req, err.Error())
	}
	if !slices.Contains(r.Cleanup, req.Name) {
		return deny(req, fmt.Sprintf("namespace %s is not marked for cleanup on the record of %s", req.Name, environment))
	}
	return &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}
}

// Handler answers AdmissionReview v1 requests. It must be registered as CleanupWebhook
// describes.
// decideCleanupLabel keeps CleanupLabel as it was set at creation, and EnvironmentLabel off a
// namespace marked with it, through the namespace and its subresources.
func decideCleanupLabel(req *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	var before, after struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	if err := json.Unmarshal(req.OldObject.Raw, &before); err != nil {
		return deny(req, fmt.Sprintf("the old namespace is unreadable: %v", err))
	}
	if err := json.Unmarshal(req.Object.Raw, &after); err != nil {
		return deny(req, fmt.Sprintf("the namespace is unreadable: %v", err))
	}
	old, marked := before.Metadata.Labels[CleanupLabel]
	if !marked {
		if _, added := after.Metadata.Labels[CleanupLabel]; added {
			return deny(req, fmt.Sprintf("the label %s is set only when the operator creates a namespace, never on %s", CleanupLabel, req.Name))
		}
		return &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}
	}
	if now, ok := after.Metadata.Labels[CleanupLabel]; !ok || now != old {
		return deny(req, fmt.Sprintf("the label %s of namespace %s never changes", CleanupLabel, req.Name))
	}
	if _, ok := after.Metadata.Labels[EnvironmentLabel]; ok {
		return deny(req, fmt.Sprintf("namespace %s was created again for cleanup only: it never takes %s", req.Name, EnvironmentLabel))
	}
	return &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}
}

func (a CleanupAdmission) Handler() (http.Handler, error) {
	if a.Operator == "" || a.Record == nil || a.Namespaces == nil {
		return nil, fmt.Errorf("barrier: the cleanup admission needs the operator, the record and a reader of namespaces")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxReview+1))
		if err != nil || len(body) > maxReview {
			http.Error(w, "the review is unreadable or larger than allowed", http.StatusBadRequest)
			return
		}
		review := &admissionv1.AdmissionReview{}
		if err := json.Unmarshal(body, review); err != nil || review.Request == nil {
			http.Error(w, fmt.Sprintf("decode the review: %v", err), http.StatusBadRequest)
			return
		}
		out := &admissionv1.AdmissionReview{TypeMeta: review.TypeMeta, Response: a.Decide(r.Context(), review.Request)}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}), nil
}

// ClusterNamespaces are the namespaces of the cluster itself, where no environment lives.
var ClusterNamespaces = []string{"kube-system", "kube-public", "kube-node-lease"}

// ExemptNamespaces is the one list of the namespaces whose CREATEs the cleanup admission is not
// sent, sorted and without repeats: ClusterNamespaces, server (the namespace the barrier's
// webhook server runs in) and extra. The server's own namespace is always in it: a CREATE there
// sent to the server would need the server up to create the server's pods, and a cell whose
// barrier is down could never bring it back. No environment may be named in it.
func ExemptNamespaces(server string, extra ...string) []string {
	out := append(append(slices.Clone(ClusterNamespaces), server), extra...)
	out = slices.DeleteFunc(out, func(ns string) bool { return ns == "" })
	slices.Sort(out)
	return slices.Compact(out)
}

// CleanupWebhooks are the registrations of the cleanup admission at client, all failing
// closed:
//   - namespaces: the operator's CREATE and DELETE of namespaces;
//   - labels: every UPDATE of a namespace that is or becomes marked with CleanupLabel, and of
//     its status and finalize subresources;
//   - objects: every UPDATE in a namespace the API server's cache shows marked with
//     CleanupLabel. Its rule sends no subresource: a write through one creates nothing, and
//     the status writes of the controllers of what was left under the name must pass for them
//     to finish with it;
//   - finalizers: every UPDATE, of an object or of any of its subresources, that adds a
//     finalizer, in every namespace but exempt. A finalizer added to what was left in a
//     namespace created again for cleanup would hold the namespace controller, and the cleanup
//     would never end (#1323). Past finalizersExactBound finalizers it is also sent some that
//     add none, which the handler admits. Like creates, it reads no label of the namespace from
//     the cache, and answers within 3 seconds or fails;
//   - creates: every CREATE of a namespaced resource but an Event, in every namespace but
//     exempt (ExemptNamespaces). It has no namespace selector, so its choice reads no label of
//     the namespace from the cache, and a CREATE in a namespace created again for cleanup is
//     sent here whichever incarnation the cache shows, or none (#1298). The handler reads the
//     namespace from the API server. It answers within 3 seconds or fails: while the server is
//     down, every CREATE outside exempt is refused, which is why its own namespace is exempt.
//
// The others wait the API server's default of 10 seconds.
func CleanupWebhooks(client admissionregistrationv1.WebhookClientConfig, operator string, exempt []string) []admissionregistrationv1.ValidatingWebhook {
	fail, none, timeout := admissionregistrationv1.Fail, admissionregistrationv1.SideEffectClassNone, int32(10)
	cluster, namespaced := admissionregistrationv1.ClusterScope, admissionregistrationv1.NamespacedScope
	marked := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: CleanupLabel, Operator: metav1.LabelSelectorOpExists}}}
	hook := func(name string, ops []admissionregistrationv1.OperationType, rule admissionregistrationv1.Rule) admissionregistrationv1.ValidatingWebhook {
		return admissionregistrationv1.ValidatingWebhook{
			Name: name + "." + CleanupWebhookName, ClientConfig: client,
			Rules:         []admissionregistrationv1.RuleWithOperations{{Operations: ops, Rule: rule}},
			FailurePolicy: &fail, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
		}
	}
	create, update, del := admissionregistrationv1.Create, admissionregistrationv1.Update, admissionregistrationv1.Delete
	namespaces := hook("namespaces", []admissionregistrationv1.OperationType{create, del},
		admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}, Scope: &cluster})
	// A dry run is checked against the record and leaves it alone.
	dryRunFree := admissionregistrationv1.SideEffectClassNoneOnDryRun
	namespaces.SideEffects = &dryRunFree
	namespaces.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "operator", Expression: fmt.Sprintf("request.userInfo.username == %q", operator)}}
	labels := hook("labels", []admissionregistrationv1.OperationType{update},
		admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces", "namespaces/status", "namespaces/finalize"}, Scope: &cluster})
	labels.ObjectSelector = marked
	objects := hook("objects", []admissionregistrationv1.OperationType{update},
		admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*"}, Scope: &namespaced})
	objects.NamespaceSelector = marked
	creates := hook("creates", []admissionregistrationv1.OperationType{create},
		admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*"}, Scope: &namespaced})
	names := make([]string, len(exempt))
	for i, ns := range exempt {
		names[i] = fmt.Sprintf("%q", ns)
	}
	notExempt := admissionregistrationv1.MatchCondition{Name: "not-exempt", Expression: fmt.Sprintf("!(request.namespace in [%s])", strings.Join(names, ", "))}
	// Events are left out: they expire with their lease, and every pod's would be sent here.
	creates.MatchConditions = []admissionregistrationv1.MatchCondition{notExempt, {Name: "not-an-event", Expression: notAnEventCEL}}
	short := int32(3)
	creates.TimeoutSeconds = &short
	finalizers := hook("finalizers", []admissionregistrationv1.OperationType{update},
		admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*/*"}, Scope: &namespaced})
	finalizers.MatchConditions = []admissionregistrationv1.MatchCondition{notExempt, {Name: "adds-a-finalizer", Expression: addsAFinalizerCEL}}
	finalizers.TimeoutSeconds = &short
	return []admissionregistrationv1.ValidatingWebhook{namespaces, labels, objects, creates, finalizers}
}

// finalizersExactBound is the longest list of finalizers whose additions addsAFinalizerCEL
// counts exactly. The count costs about the product of the two lengths, and the API server
// refuses a request whose match conditions cost more than its CEL budget (#1323). Longer lists
// are compared whole, at a cost linear in their length.
const finalizersExactBound = 32

// addsAFinalizerCEL holds for an UPDATE whose object carries some finalizer more times than its
// old object did: a new one, one swapped for another, or one held once more, whatever the
// length of the list (finalizers may repeat, and releasesOnly counts them the same way). When
// either list is longer than finalizersExactBound it holds whenever the lists differ, and the
// handler counts (addsFinalizer). The object of a subresource without metadata.finalizers, such
// as a Scale, adds none.
var addsAFinalizerCEL = fmt.Sprintf("has(object.metadata) && has(object.metadata.finalizers) && "+
	"(!has(oldObject.metadata) || !has(oldObject.metadata.finalizers) || "+
	"(size(object.metadata.finalizers) > %[1]d || size(oldObject.metadata.finalizers) > %[1]d ? "+
	"object.metadata.finalizers != oldObject.metadata.finalizers : "+
	"object.metadata.finalizers.exists(f, size(object.metadata.finalizers.filter(x, x == f)) > "+
	"size(oldObject.metadata.finalizers.filter(x, x == f)))))", finalizersExactBound)

// notAnEventCEL holds for a request that does not write an Event, of either API. A resource
// named events in any other group is no Event: it does not expire.
const notAnEventCEL = "!(request.resource.resource == 'events' && (request.resource.group == '' || request.resource.group == 'events.k8s.io'))"

// notTheReleaseFinalizerCEL holds for a request that is not an update of an EnvironmentRelease
// whose one change is the operator's finalizer added: same spec, labels, annotations and
// owners, and the finalizers of the stored release with that one added.
// The fence's rule matches no subresource, so the request never names one.
const notTheReleaseFinalizerCEL = `!(request.resource.group == 'runtime.getloopscale.com' && request.resource.resource == 'environmentreleases' && ` +
	`request.operation == 'UPDATE' && object.spec == oldObject.spec && ` +
	`(has(object.metadata.labels) ? object.metadata.labels : {}) == (has(oldObject.metadata.labels) ? oldObject.metadata.labels : {}) && ` +
	`(has(object.metadata.annotations) ? object.metadata.annotations : {}) == (has(oldObject.metadata.annotations) ? oldObject.metadata.annotations : {}) && ` +
	`(has(object.metadata.ownerReferences) ? object.metadata.ownerReferences : []) == (has(oldObject.metadata.ownerReferences) ? oldObject.metadata.ownerReferences : []) && ` +
	`has(object.metadata.finalizers) && '` + loopruntimev1.EnvironmentReleaseFinalizer + `' in object.metadata.finalizers && ` +
	`!(has(oldObject.metadata.finalizers) && '` + loopruntimev1.EnvironmentReleaseFinalizer + `' in oldObject.metadata.finalizers) && ` +
	`object.metadata.finalizers.all(f, f == '` + loopruntimev1.EnvironmentReleaseFinalizer + `' || (has(oldObject.metadata.finalizers) && f in oldObject.metadata.finalizers)) && ` +
	`(!has(oldObject.metadata.finalizers) || oldObject.metadata.finalizers.all(f, f in object.metadata.finalizers)))`
