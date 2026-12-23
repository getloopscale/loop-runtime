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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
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
//   - every write in a namespace marked with CleanupLabel, by anyone: refused, but an update
//     that only removes finalizers (the release of the hold, the garbage collector's). A
//     DELETE is not sent here;
//   - the CREATEs of SystemCreators in any namespace: refused in one marked with CleanupLabel.
//
// The API server picks the namespaces a registration's namespaceSelector matches from its
// namespace cache, which can still hold the namespace gone before when the operator creates
// the name again (#1249). So the writes in a namespace are decided on the namespace as
// Namespaces reads it from the API server, and the CREATEs of the controllers that write in
// every new namespace are sent here whatever the cache says. The selector only keeps the other
// writes from being sent here for every namespace.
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

// Decide answers one admission request.
func (a CleanupAdmission) Decide(ctx context.Context, req *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	allow := &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}
	if req.Resource.Group != "" || req.Resource.Resource != "namespaces" {
		if req.Operation == admissionv1.Update && releasesOnly(req) {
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
	if _, ok := ns.Metadata.Labels[EnvironmentLabel]; ok {
		return deny(req, fmt.Sprintf("the operator never creates or deletes a namespace with %s", EnvironmentLabel))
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

// CleanupWebhooks are the registrations of the cleanup admission at client, all failing
// closed: the operator's CREATE and DELETE of namespaces; every UPDATE of a namespace that is
// or becomes marked with CleanupLabel and of its status and finalize subresources; every
// CREATE and UPDATE in such a namespace, as the API server's cache sees it; every CREATE but
// an Event's in a namespace the cache shows with EnvironmentLabel; and the CREATEs of
// ServiceAccounts and ConfigMaps by SystemCreators in every namespace, whatever the cache sees.
// The last answers within 3 seconds or fails: the controllers try again, so a webhook down
// shows as a new namespace's ServiceAccount and CA late. The others wait the API server's
// default of 10 seconds, and a write both match waits for both.
func CleanupWebhooks(client admissionregistrationv1.WebhookClientConfig, operator string) []admissionregistrationv1.ValidatingWebhook {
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
	objects := hook("objects", []admissionregistrationv1.OperationType{create, update},
		admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*"}, Scope: &namespaced})
	objects.NamespaceSelector = marked
	// A replica's namespace cache can still show the namespace gone before under the name of
	// one created again for cleanup: the environment's, with EnvironmentLabel. Its CREATEs
	// are sent here too and decided on the namespace read from the API server (#1298). A
	// cache miss is read from storage by the API server, and finds the namespace as it is.
	// Events are left out: they expire with their lease, and every pod's would be sent here.
	stale := hook("stale", []admissionregistrationv1.OperationType{create},
		admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*"}, Scope: &namespaced})
	stale.NamespaceSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: EnvironmentLabel, Operator: metav1.LabelSelectorOpExists}}}
	stale.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "not-an-event", Expression: notAnEventCEL}}
	system := hook("system", []admissionregistrationv1.OperationType{create},
		admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"serviceaccounts", "configmaps"}, Scope: &namespaced})
	creators := make([]string, len(SystemCreators))
	for i, u := range SystemCreators {
		creators[i] = fmt.Sprintf("%q", u)
	}
	system.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "system-creators",
		Expression: fmt.Sprintf("request.userInfo.username in [%s]", strings.Join(creators, ", "))}}
	short := int32(3)
	system.TimeoutSeconds = &short
	return []admissionregistrationv1.ValidatingWebhook{namespaces, labels, objects, stale, system}
}

// notAnEventCEL holds for a request that does not write an Event, of either API.
const notAnEventCEL = "request.resource.resource != 'events'"
