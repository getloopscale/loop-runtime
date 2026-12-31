// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// WebhookName is the name the barrier webhook must have in its ValidatingWebhookConfiguration:
// the API server prefixes the webhook's audit annotation keys with it.
const WebhookName = "barrier.runtime.getloopscale.com"

// AuditAnnotation is the key, in the audit event of an admitted request, of the attempt the
// webhook put on record for it.
const AuditAnnotation = WebhookName + "/" + auditAnnotationKey

const auditAnnotationKey = "attempt"

// ControllerAuditAnnotation is the key, in the audit event of a controller's admitted request,
// of the attempt the controllers' webhook put on record for it. The key holds the attempt's ID:
// one request can be admitted more than once (an apply that creates and then, having lost the
// race for the name, updates), and the API server keeps the first value a key is given.
func ControllerAuditAnnotation(attempt string) string {
	return ControllersWebhookName + "/" + controllerAuditKey(attempt)
}

// SystemAuditAnnotation is ControllerAuditAnnotation for the attempts the system creators'
// webhook (SystemWebhook) put on record.
func SystemAuditAnnotation(attempt string) string {
	return SystemWebhookName + "/" + controllerAuditKey(attempt)
}

func controllerAuditKey(attempt string) string { return auditAnnotationKey + "." + attempt }

// fieldManagerPrefix starts the field manager of every write of the operator. The field
// manager is a request option: no mutating webhook can change it, unlike the object.
const fieldManagerPrefix = "barrier/"

// statusSubresource is the one subresource whose writes the barrier admits.
const statusSubresource = "status"

// FieldManager is the field manager a write of the operator carries: it binds the request to
// its attempt and to the operator generation that sent it.
func FieldManager(generation int64, attempt string) string {
	return fieldManagerPrefix + strconv.FormatInt(generation, 10) + "/" + attempt
}

// AttemptManager reports whether manager is the field manager of a write of the operator
// (FieldManager): an entry under it is one of the operator's own, which its next apply hands
// back to the stable manager, never another writer's.
func AttemptManager(manager string) bool {
	_, _, err := parseFieldManager(manager)
	return err == nil
}

func parseFieldManager(manager string) (int64, string, error) {
	rest, ok := strings.CutPrefix(manager, fieldManagerPrefix)
	if !ok {
		return 0, "", fmt.Errorf("field manager %q does not start with %q", manager, fieldManagerPrefix)
	}
	genText, id, ok := strings.Cut(rest, "/")
	if !ok || id == "" {
		return 0, "", fmt.Errorf("field manager %q names no attempt", manager)
	}
	gen, err := strconv.ParseInt(genText, 10, 64)
	if err != nil {
		return 0, "", fmt.Errorf("field manager %q: generation: %w", manager, err)
	}
	return gen, id, nil
}

// Admitter puts an attempt on the record of its environment, or refuses it.
type Admitter interface {
	Admit(ctx context.Context, environment string, a Attempt) error
	// Get reads the record of an environment from the API server, never from a cache.
	Get(ctx context.Context, environment string) (Record, error)
}

// Resolver reads the record of an environment and ends its pending attempts on evidence.
type Resolver interface {
	Get(ctx context.Context, environment string) (Record, error)
	Resolve(ctx context.Context, environment string, ev Evidence) error
}

// DeletionsWebhookName is the webhook that shows the barrier the DELETEs in the environments.
const DeletionsWebhookName = "deletions." + WebhookName

// WebhookConfig is who the webhook fences, and where.
type WebhookConfig struct {
	// Writer is the username the operator's requests are authenticated as. Requests of other
	// users pass untouched.
	Writer string
	// Controllers are the usernames of the controllers that write in the environments'
	// namespaces on the environments' behalf (cert-manager): in those namespaces their writes
	// are put on record and refused like the operator's, and elsewhere they pass.
	Controllers []string
	// System are the users that create objects in every namespace with no owner
	// (SystemCreators). Their CREATEs in the environments' namespaces are put on record and
	// refused once the environment closes, like a controller's write: the garbage collector
	// never deletes what they create, so one stored after its namespace is gone would outlive
	// the proof of absence. SystemWebhook sends the barrier only those CREATEs.
	System []string
	Record Admitter
	// Namespaces reads namespaces from the API server, never from a cache: a removal of a
	// finalizer that names no attempt is admitted on the name and UID of its namespace as
	// they are now (releaseOnRecord).
	Namespaces client.Reader
	// Evidence, when set, ends a pending CREATE when its object is deleted: the DELETE's
	// admission carries the stored object, and its UID is the one only that CREATE gave it.
	// cert-manager deletes the next private key Secret it created once the certificate is
	// issued, and a read could then never end that CREATE.
	Evidence Resolver
	// Environment maps the namespace of an object to its environment: false when the
	// namespace belongs to none, an error when that cannot be told now.
	Environment func(ctx context.Context, namespace string) (string, bool, error)
	// References, when set, reads the Services a written object routes to (Attempt.Routes):
	// nil for an object that is not a route, an error for a route it cannot read, which the
	// webhook refuses.
	References func(resource metav1.GroupVersionResource, object []byte) ([]ServiceRef, error)
}

// Webhooks is the registration of the handler at client: CREATE and UPDATE of every
// namespaced resource, in every version, for the requests of the fenced users (the
// operator; the controllers have ControllerWebhook), in every namespace but
// the platform's (where the operator keeps its own records). No list of kinds can leave one
// the operator writes out, an AnalysisRun as much as a ConfigMap. Nor does the selection read
// a label of the namespace: a namespace without the environment label, or recreated under the
// name of a deleted one, still sends the operator's writes to the handler, which refuses a
// namespace that maps to no open environment. The platform namespaces are told apart by
// kubernetes.io/metadata.name, which the API server sets to the namespace's name. Of the
// subresources, the status is registered: a status write of a stale leader (a Ready, a
// diagnosis) is as much the fence's as a write of the object, and the operator writes it as
// an attempt (Apply with Status). The handler refuses the other subresources' writes that
// reach it. The webhook fails closed.
//
// The one kind left out is the Event, of the core group or events.k8s.io (notAnEventCEL, as
// the cleanup admission leaves it out): the operator reports what it does with a release as
// an event, through controller-runtime's recorder, which names no attempt. An event is part
// of no revision and changes nothing an environment runs, it expires on its own, and the
// proof that a namespace is empty does not count it.
//
// The other write left out is the one that adds the operator's finalizer to an
// EnvironmentRelease and changes nothing else (notTheReleaseFinalizerCEL): the reconciler
// writes it before any effect of a revision, under its stable field manager, conditional on
// the read. A release is the input of the effects, not one of them, and its spec is the
// delivery agent's alone (loop-runtime-environment-release). Any leader would add the same
// finalizer, so a stale one adding it changes nothing.
func Webhooks(client admissionregistrationv1.WebhookClientConfig, fenced []string, platform ...string) []admissionregistrationv1.ValidatingWebhook {
	users := make([]string, 0, len(fenced))
	for _, u := range fenced {
		users = append(users, strconv.Quote(u))
	}
	fail, side, timeout := admissionregistrationv1.Fail, admissionregistrationv1.SideEffectClassNoneOnDryRun, int32(10)
	namespaced := admissionregistrationv1.NamespacedScope
	selector := &metav1.LabelSelector{}
	if len(platform) > 0 {
		selector.MatchExpressions = append(selector.MatchExpressions, metav1.LabelSelectorRequirement{
			Key: corev1.LabelMetadataName, Operator: metav1.LabelSelectorOpNotIn, Values: platform,
		})
	}
	ignore, deletionTimeout := admissionregistrationv1.Ignore, int32(5)
	var outside []admissionregistrationv1.MatchCondition
	names := make([]string, 0, len(platform))
	for _, ns := range platform {
		names = append(names, strconv.Quote(ns))
	}
	if len(names) > 0 {
		outside = append(outside, admissionregistrationv1.MatchCondition{
			Name: "outside-the-platform", Expression: "!(request.namespace in [" + strings.Join(names, ", ") + "])",
		})
	}
	// "*" matches every resource and none of their subresources: the status is registered
	// on its own.
	writes := admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*", "*/" + statusSubresource}, Scope: &namespaced}
	deletions := admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*"}, Scope: &namespaced}
	return []admissionregistrationv1.ValidatingWebhook{{
		Name:         WebhookName,
		ClientConfig: client,
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
			Rule:       writes,
		}},
		NamespaceSelector: selector,
		MatchConditions: []admissionregistrationv1.MatchCondition{{
			Name: "fenced", Expression: "request.userInfo.username in [" + strings.Join(users, ", ") + "]",
		}, {Name: "not-an-event", Expression: notAnEventCEL}, {Name: "not-the-release-finalizer", Expression: notTheReleaseFinalizerCEL}},
		FailurePolicy: &fail, SideEffects: &side, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	}, {
		// Every user's DELETEs, which the handler only observes: it never refuses one, and a
		// DELETE it did not see leaves a CREATE pending, never ends one.
		Name:         DeletionsWebhookName,
		ClientConfig: client,
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Delete},
			Rule:       deletions,
		}},
		// No namespace selector: the API server reads the namespace to match one, and answers
		// 404 to a DELETE in a namespace that is gone, before any failure policy applies. The
		// orphans a gone namespace keeps could then never be deleted. The platform namespaces
		// are left out by name instead.
		NamespaceSelector: &metav1.LabelSelector{},
		MatchConditions:   outside,
		FailurePolicy:     &ignore, SideEffects: &side, TimeoutSeconds: &deletionTimeout, AdmissionReviewVersions: []string{"v1"},
	}}
}

// ControllersWebhookName is the webhook that sends the barrier the writes of the controllers
// of WebhookConfig.
const ControllersWebhookName = "controllers." + WebhookName

// AddsDependentCEL selects the writes that name an owner their object did not: a CREATE that
// names one, an update that adds one. It matches AddsOwner, which the handlers check again.
const AddsDependentCEL = `has(object.metadata.ownerReferences) && size(object.metadata.ownerReferences) > 0 && (` +
	`request.operation == 'CREATE' || !has(oldObject.metadata.ownerReferences) || ` +
	`object.metadata.ownerReferences.exists(r, !oldObject.metadata.ownerReferences.exists(o, ` +
	`o.apiVersion == r.apiVersion && o.name == r.name && o.uid == r.uid)))`

// ControllerWebhook is the registration of the handler at client for the writes of the
// controllers (cert-manager in a cell). It selects, in the namespaces that carry the
// environment label, only the writes that add a dependent, so that while the barrier is down
// those fail closed and the controller's other writes (Events, updates that keep their owners,
// writes outside the environments) go through. The handler still refuses a controller's write
// in a labelled namespace whose environment it cannot tell.
func ControllerWebhook(client admissionregistrationv1.WebhookClientConfig, controllers []string) admissionregistrationv1.ValidatingWebhook {
	users := make([]string, 0, len(controllers))
	for _, u := range controllers {
		users = append(users, strconv.Quote(u))
	}
	fail, side, timeout := admissionregistrationv1.Fail, admissionregistrationv1.SideEffectClassNoneOnDryRun, int32(10)
	namespaced := admissionregistrationv1.NamespacedScope
	return admissionregistrationv1.ValidatingWebhook{
		Name:         ControllersWebhookName,
		ClientConfig: client,
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*"}, Scope: &namespaced},
		}},
		NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: EnvironmentLabel, Operator: metav1.LabelSelectorOpExists,
		}}},
		MatchConditions: []admissionregistrationv1.MatchCondition{
			{Name: "controllers", Expression: "request.userInfo.username in [" + strings.Join(users, ", ") + "]"},
			{Name: "adds-a-dependent", Expression: AddsDependentCEL},
		},
		FailurePolicy: &fail, SideEffects: &side, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	}
}

// SystemWebhookName is the webhook that sends the barrier the CREATEs of the system creators.
const SystemWebhookName = "system." + WebhookName

// SystemWebhook is the registration of the handler at client for the CREATEs of users (the
// SystemCreators in a cell) of the ServiceAccounts and ConfigMaps they create in every
// namespace, with no owner. It selects every namespace, and the handler tells an environment's
// by WebhookConfig.Environment, which must read the namespace from the API server: a namespace
// selector reads the API server's namespace cache, which can still hold a namespace of the same
// name gone before, without the environment label, and would let the CREATE pass on no record.
// The cleanup admission (CleanupWebhooks) already sends the barrier these same CREATEs in every
// namespace. It answers within 3 seconds or fails closed: the controllers try again, so a
// barrier down shows as a new namespace's ServiceAccount and CA late, never as an object on no
// record. It is not sent the CREATEs in exempt (ExemptNamespaces): the barrier's own pods need
// their namespace's ServiceAccount and CA to start, and a cell whose barrier is down could not
// bring it back (#1296).
func SystemWebhook(client admissionregistrationv1.WebhookClientConfig, users, exempt []string) admissionregistrationv1.ValidatingWebhook {
	quoted := make([]string, 0, len(users))
	for _, u := range users {
		quoted = append(quoted, strconv.Quote(u))
	}
	fail, side, timeout := admissionregistrationv1.Fail, admissionregistrationv1.SideEffectClassNoneOnDryRun, int32(3)
	namespaced := admissionregistrationv1.NamespacedScope
	return admissionregistrationv1.ValidatingWebhook{
		Name:         SystemWebhookName,
		ClientConfig: client,
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"},
				Resources: []string{"serviceaccounts", "configmaps"}, Scope: &namespaced},
		}},
		MatchConditions: []admissionregistrationv1.MatchCondition{
			notExemptCondition(exempt),
			{Name: "system-creators", Expression: "request.userInfo.username in [" + strings.Join(quoted, ", ") + "]"},
		},
		FailurePolicy: &fail, SideEffects: &side, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	}
}

// notExemptCondition holds for a request outside the namespaces of exempt.
func notExemptCondition(exempt []string) admissionregistrationv1.MatchCondition {
	names := make([]string, len(exempt))
	for i, ns := range exempt {
		names[i] = strconv.Quote(ns)
	}
	return admissionregistrationv1.MatchCondition{Name: "not-exempt", Expression: "!(request.namespace in [" + strings.Join(names, ", ") + "])"}
}

// maxReview bounds the AdmissionReview body read. A request to the API server is at most 3 MiB,
// and the review carries the object and, on an update, the old object, each encoded again by
// the API server: JSON escapes some single bytes as six (\u003c for <), so each can take six
// times its size (#1323). A review over this bound is refused, and a webhook failing closed
// then refuses a write the API server accepts.
const maxReview = 2*6*(3<<20) + 1<<20

// Handler answers AdmissionReview v1 requests. It must be registered as WebhookName, with
// failurePolicy Fail, sideEffects NoneOnDryRun, for CREATE and UPDATE of every kind the
// operator writes: a write the webhook did not see is not on record.
func Handler(cfg WebhookConfig) (http.Handler, error) {
	if cfg.Writer == "" || cfg.Record == nil || cfg.Environment == nil || cfg.Namespaces == nil {
		return nil, errors.New("barrier: the webhook needs the writer's username, a record, an environment mapping and a namespace reader")
	}
	// A controller's CREATE that adds no dependent passes on no record, so a system creator
	// also listed as a controller would escape the fence.
	for _, u := range cfg.System {
		if u == cfg.Writer || slices.Contains(cfg.Controllers, u) {
			return nil, fmt.Errorf("barrier: %s is listed as a system creator and as the operator or a controller", u)
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxReview+1))
		if err != nil {
			http.Error(w, fmt.Sprintf("read the review: %v", err), http.StatusBadRequest)
			return
		}
		if len(body) > maxReview {
			http.Error(w, "the review is larger than 8 MiB", http.StatusRequestEntityTooLarge)
			return
		}
		review := &admissionv1.AdmissionReview{}
		if err := json.Unmarshal(body, review); err != nil {
			http.Error(w, fmt.Sprintf("decode the review: %v", err), http.StatusBadRequest)
			return
		}
		if review.Request == nil {
			http.Error(w, "the review has no request", http.StatusBadRequest)
			return
		}
		out := &admissionv1.AdmissionReview{TypeMeta: review.TypeMeta, Response: cfg.answer(r.Context(), review.Request)}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(out); err != nil {
			http.Error(w, fmt.Sprintf("encode the answer: %v", err), http.StatusInternalServerError)
		}
	}), nil
}

// AttemptOf builds the attempt an admission request of the operator carries. Its identity and
// generation come from the request's field manager, never from the object: a mutating
// webhook runs before this one and may change the object, but not the request's options.
func AttemptOf(req *admissionv1.AdmissionRequest) (Attempt, error) {
	var opts struct {
		FieldManager string `json:"fieldManager"`
	}
	if err := json.Unmarshal(req.Options.Raw, &opts); err != nil {
		return Attempt{}, fmt.Errorf("the request carries no readable options: %w", err)
	}
	gen, id, err := parseFieldManager(opts.FieldManager)
	if err != nil {
		return Attempt{}, fmt.Errorf("a write of the operator must name its attempt in its field manager: %w", err)
	}
	a, err := attemptOf(req)
	a.ID, a.Generation = id, gen
	return a, err
}

// ControllerAttemptOf builds the attempt of a controller's admission request. A controller
// names no attempt: the request's UID, unique to this admission, is its ID, and it is
// admitted for the record's current generation.
func ControllerAttemptOf(req *admissionv1.AdmissionRequest) (Attempt, error) {
	if req.UID == "" {
		return Attempt{}, errors.New("the admission request has no UID")
	}
	// The attempt is found in the audit log by the annotation that names it: a UID that
	// makes no valid annotation key would leave it pending for good.
	if errs := validation.IsQualifiedName(ControllerAuditAnnotation(string(req.UID))); len(errs) > 0 {
		return Attempt{}, fmt.Errorf("the admission request's UID %q makes no audit annotation key: %s", req.UID, strings.Join(errs, "; "))
	}
	a, err := attemptOf(req)
	a.ID, a.Controller = string(req.UID), true
	return a, err
}

// attemptOf reads what a write is from its admission request: verb, resource, object, UID,
// the version an update is conditional on, and the owners the object names.
func attemptOf(req *admissionv1.AdmissionRequest) (Attempt, error) {
	var obj, old struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	if err := json.Unmarshal(req.Object.Raw, &obj); err != nil {
		return Attempt{}, fmt.Errorf("the request carries no readable object: %w", err)
	}
	// The resource as the writer requested it: a read of another version may answer 404 for
	// an object that still exists.
	gvr := req.Resource
	if req.RequestResource != nil {
		gvr = *req.RequestResource
	}
	a := Attempt{
		Writer: req.UserInfo.Username,
		Group:  gvr.Group, Version: gvr.Version, Resource: gvr.Resource, Namespace: req.Namespace, Name: obj.Metadata.Name,
	}
	for _, ref := range obj.Metadata.OwnerReferences {
		a.Owners = append(a.Owners, OwnerRef{APIVersion: ref.APIVersion, Name: ref.Name, UID: ref.UID})
	}
	switch req.SubResource {
	case "":
	case statusSubresource:
		// A status write changes the object's status alone, and only an update can: the
		// object exists, and the status write is conditional on its version like any update.
		if req.Operation != admissionv1.Update {
			return Attempt{}, fmt.Errorf("the barrier admits updates of the status subresource, not %s", req.Operation)
		}
		a.Subresource = statusSubresource
	default:
		return Attempt{}, fmt.Errorf("the barrier admits writes of objects and of their status, not of their %s subresource", req.SubResource)
	}
	switch req.Operation {
	case admissionv1.Create:
		a.Verb, a.UID = VerbCreate, obj.Metadata.UID
		if a.UID == "" {
			return Attempt{}, errors.New("the API server gave the object no UID before admission")
		}
	case admissionv1.Update:
		if err := json.Unmarshal(req.OldObject.Raw, &old); err != nil {
			return Attempt{}, fmt.Errorf("the update carries no readable old object: %w", err)
		}
		// The API server checks the update's resourceVersion against the stored object before
		// validating admission, so the old object's version is the one the write is
		// conditional on, provided the operator sent one (Writer.Update refuses otherwise).
		a.Verb, a.UID, a.ResourceVersion = VerbUpdate, old.Metadata.UID, old.Metadata.ResourceVersion
	default:
		return Attempt{}, fmt.Errorf("the barrier admits CREATE and UPDATE, not %s", req.Operation)
	}
	return a, nil
}

func (cfg WebhookConfig) answer(ctx context.Context, req *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	resp := &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}
	if req.Operation == admissionv1.Delete {
		cfg.observeDeletion(ctx, req)
		return resp
	}
	controller := slices.Contains(cfg.Controllers, req.UserInfo.Username)
	system := !controller && req.UserInfo.Username != cfg.Writer && slices.Contains(cfg.System, req.UserInfo.Username)
	if req.UserInfo.Username != cfg.Writer && !controller && !system {
		return resp
	}
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return resp
	}
	// A dry run stores nothing, and the record is a side effect: the webhook is registered
	// with sideEffects NoneOnDryRun and leaves the record alone.
	if req.DryRun != nil && *req.DryRun {
		return resp
	}
	if !controller && releasesOnly(req) && !namesAttempt(req) {
		// A removal of a finalizer that names no attempt has no generation the record could
		// fence: it is admitted only where its decision is already on record, in a state no
		// later write takes back (#1528). A write that names an attempt (Writer.Apply of a
		// revision that drops a finalizer) is that attempt's, and goes through the record.
		if why := cfg.releaseOnRecord(ctx, req); why != "" {
			return deny(req, why)
		}
		return resp
	}
	env, ok, err := cfg.Environment(ctx, req.Namespace)
	switch {
	case err != nil:
		// The namespace may be an environment's: a write passed now could store a dependent
		// of a root already retired.
		return deny(req, fmt.Sprintf("the barrier cannot tell the environment of namespace %q: %v", req.Namespace, err))
	case !ok && (controller || system):
		// A controller writes outside the environments too (its own namespace, the
		// platform's certificates), and a system creator in every namespace; those writes
		// are not an environment's.
		return resp
	case !ok:
		return deny(req, fmt.Sprintf("namespace %q belongs to no environment", req.Namespace))
	}
	attempt := AttemptOf
	if controller || system {
		attempt = ControllerAttemptOf
	}
	if system {
		attempt = func(req *admissionv1.AdmissionRequest) (Attempt, error) {
			a, err := ControllerAttemptOf(req)
			a.System = true
			return a, err
		}
	}
	a, err := attempt(req)
	if err != nil {
		return deny(req, err.Error())
	}
	if cfg.References != nil {
		resource := req.Resource
		if req.RequestResource != nil {
			resource = *req.RequestResource
		}
		if a.Routes, err = cfg.References(resource, req.Object.Raw); err != nil {
			return deny(req, fmt.Sprintf("the barrier cannot read the routes of %s %s/%s: %v", resource.Resource, a.Namespace, a.Name, err))
		}
	}
	if controller && !addsDependent(req, a) {
		// Only a write that adds a dependent can leave one behind a retired root. A write
		// that names no owner (cert-manager's Events, which expire without a DELETE) adds
		// none, nor does an update of a dependent that keeps its owners: once the owner goes,
		// the garbage collector deletes the object and an update in flight cannot store it.
		return resp
	}
	if err := cfg.Record.Admit(ctx, env, a); err != nil {
		return deny(req, fmt.Sprintf("attempt %s is not admitted: %v", a.ID, err))
	}
	// The audit event of the request then names the attempt the webhook recorded for it. A
	// controller's attempt is not the request's Audit-ID: the audit log is searched for it.
	key := auditAnnotationKey
	if controller || system {
		key = controllerAuditKey(a.ID)
	}
	resp.AuditAnnotations = map[string]string{key: a.ID}
	return resp
}

// releaseOnRecord says why the operator's removal of a finalizer that names no attempt is
// refused, or "" when it is one of three, each decided on record before it is sent:
//   - HoldFinalizer of the hold in a namespace of the environment whose name and UID the
//     drained record holds as released (Verifier's proof, MarkReleased);
//   - HoldFinalizer of the hold in a namespace created again for cleanup: it carries
//     CleanupLabel, which only the operator's CREATE sets and the cleanup admission admits only
//     for a name the drained record marks for cleanup (Verifier.releaseLeft);
//   - EnvironmentReleaseFinalizer of a release being deleted, in a namespace whose name and UID
//     the drained record holds as deleting (envdeletion);
//   - CellEnvironmentFinalizer of the namespace's CellEnvironment being deleted, in a namespace
//     whose name and UID the Deleted record holds as released: the proof of absence found
//     nothing else there, and the parameter is the last thing the namespace waits for (#2030).
//
// A stale leader may send one of them after a newer generation took over, and the API server
// may store it later still. Neither changes the answer: the phase only moves forward, Released,
// Deleting and Cleanup only grow, a deletionTimestamp is never taken back, and a namespace
// created again under the name has another UID, so what was admitted stays admissible. Any other
// removal (the finalizer of an ownership root, a release that is not being deleted) must name
// an attempt, which the record admits only for the current generation and keeps pending until
// its write ends.
func (cfg WebhookConfig) releaseOnRecord(ctx context.Context, req *admissionv1.AdmissionRequest) string {
	removed, ok := removedFinalizer(req)
	if !ok {
		return "the operator removes more than one finalizer with no attempt: only the release of a hold, of a deleted release or of a deleted parameter may name none"
	}
	resource := req.Resource
	if req.RequestResource != nil {
		resource = *req.RequestResource
	}
	hold := resource.Group == rbacv1.GroupName && resource.Resource == "rolebindings" && req.Name == HoldName && removed == HoldFinalizer
	release := resource.Group == loopruntimev1.GroupVersion.Group && resource.Resource == "environmentreleases" &&
		removed == loopruntimev1.EnvironmentReleaseFinalizer && beingDeleted(req)
	parameter := isParameter(resource.Group, resource.Resource, req.Name) && removed == loopruntimev1.CellEnvironmentFinalizer && beingDeleted(req)
	if !hold && !release && !parameter {
		return fmt.Sprintf("the operator removes finalizer %q of %s %s/%s with no attempt: only the release of a hold, of a deleted release or of a deleted parameter may name none",
			removed, resource.Resource, req.Namespace, req.Name)
	}
	ns := &corev1.Namespace{}
	if err := cfg.Namespaces.Get(ctx, client.ObjectKey{Name: req.Namespace}, ns); err != nil {
		return fmt.Sprintf("read namespace %s: %v", req.Namespace, err)
	}
	if parameter {
		return cfg.parameterReleased(ctx, ns)
	}
	if env := ns.Labels[CleanupLabel]; hold && env != "" {
		r, err := cfg.Record.Get(ctx, env)
		if err != nil {
			return fmt.Sprintf("read the record of %s: %v", env, err)
		}
		if !slices.Contains(r.Cleanup, ns.Name) {
			return fmt.Sprintf("namespace %s carries the cleanup label of %s and is not marked for cleanup on its record", ns.Name, env)
		}
		return ""
	}
	env := ns.Labels[EnvironmentLabel]
	if env == "" {
		return fmt.Sprintf("namespace %s belongs to no environment", ns.Name)
	}
	r, err := cfg.Record.Get(ctx, env)
	if err != nil {
		return fmt.Sprintf("read the record of %s: %v", env, err)
	}
	if !r.Drained() {
		return fmt.Sprintf("the record of %s is %s with %d pending: a finalizer is removed with no attempt only once it is closed and drained", env, r.Phase, len(r.Pending))
	}
	marked, ok := r.ReleasedUID(ns.Name)
	what := "release of the hold"
	if release {
		marked, ok = r.DeletingUID(ns.Name)
		what = "deletion"
	}
	if !ok || marked != ns.UID {
		return fmt.Sprintf("the record of %s has no %s of namespace %s of UID %s (on record: %q)", env, what, ns.Name, ns.UID, marked)
	}
	return ""
}

// parameterReleased says why the release of the parameter of namespace ns is refused, or ""
// when the record of its environment is Deleted and holds the namespace's name and UID as
// released. Deleted is the last phase and the release is never taken back, so a stale leader's
// release stays admissible.
func (cfg WebhookConfig) parameterReleased(ctx context.Context, ns *corev1.Namespace) string {
	env := ns.Labels[EnvironmentLabel]
	if env == "" {
		return fmt.Sprintf("the parameter's namespace %s belongs to no environment", ns.Name)
	}
	r, err := cfg.Record.Get(ctx, env)
	if err != nil {
		return fmt.Sprintf("read the record of %s: %v", env, err)
	}
	if r.Phase != PhaseDeleted {
		return fmt.Sprintf("the record of %s is %s: the parameter of namespace %s is released only once the environment is Deleted", env, r.Phase, ns.Name)
	}
	if released, ok := r.ReleasedUID(ns.Name); !ok || released != ns.UID {
		return fmt.Sprintf("the record of %s has no release of the hold of namespace %s of UID %s (on record: %q)", env, ns.Name, ns.UID, released)
	}
	return ""
}

// removedFinalizer returns the one finalizer an update removes, if every entry it removes is
// that one finalizer: a duplicated finalizer goes in one update, as its owner removes every
// copy of it (releasesOnly has checked that the update adds none).
func removedFinalizer(req *admissionv1.AdmissionRequest) (string, bool) {
	var before, after struct {
		Metadata struct {
			Finalizers []string `json:"finalizers"`
		} `json:"metadata"`
	}
	if json.Unmarshal(req.OldObject.Raw, &before) != nil || json.Unmarshal(req.Object.Raw, &after) != nil {
		return "", false
	}
	left := slices.Clone(before.Metadata.Finalizers)
	for _, f := range after.Metadata.Finalizers {
		i := slices.Index(left, f)
		if i < 0 {
			return "", false
		}
		left = slices.Delete(left, i, i+1)
	}
	if len(left) == 0 || slices.ContainsFunc(left, func(f string) bool { return f != left[0] }) {
		return "", false
	}
	return left[0], true
}

// beingDeleted reports whether the old object of an update carries a deletionTimestamp.
func beingDeleted(req *admissionv1.AdmissionRequest) bool {
	var old struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	return json.Unmarshal(req.OldObject.Raw, &old) == nil && old.Metadata.DeletionTimestamp != nil
}

// namesAttempt reports whether a request's field manager names an attempt of the barrier.
func namesAttempt(req *admissionv1.AdmissionRequest) bool {
	var opts struct {
		FieldManager string `json:"fieldManager"`
	}
	if json.Unmarshal(req.Options.Raw, &opts) != nil {
		return false
	}
	_, _, err := parseFieldManager(opts.FieldManager)
	return err == nil
}

// releasesOnly reports whether an update only removes finalizers: the object is the same as
// before but for fewer finalizers. The webhook cannot tell a conditional update from an
// unconditional one (the API server fills in the resourceVersion of the latter before
// admission); the operator's release carries the version it read (Verifier.release).
func releasesOnly(req *admissionv1.AdmissionRequest) bool {
	if req.Operation != admissionv1.Update || req.SubResource != "" {
		return false
	}
	var before, after unstructured.Unstructured
	if before.UnmarshalJSON(req.OldObject.Raw) != nil || after.UnmarshalJSON(req.Object.Raw) != nil {
		return false
	}
	kept, had := after.GetFinalizers(), before.GetFinalizers()
	if len(kept) >= len(had) || !heldAsOften(had, kept) {
		return false
	}
	for _, o := range []*unstructured.Unstructured{&before, &after} {
		unstructured.RemoveNestedField(o.Object, "metadata", "finalizers")
		unstructured.RemoveNestedField(o.Object, "metadata", "managedFields")
	}
	return equality.Semantic.DeepEqual(before.Object, after.Object)
}

// addsFinalizer reports whether an update's object holds some finalizer more times than its
// old object did. An object that cannot be read is taken to add one.
func addsFinalizer(req *admissionv1.AdmissionRequest) bool {
	var before, after struct {
		Metadata struct {
			Finalizers []string `json:"finalizers"`
		} `json:"metadata"`
	}
	if json.Unmarshal(req.OldObject.Raw, &before) != nil || json.Unmarshal(req.Object.Raw, &after) != nil {
		return true
	}
	return !heldAsOften(before.Metadata.Finalizers, after.Metadata.Finalizers)
}

// heldAsOften reports whether every finalizer of after is in before at least as many times, in
// time linear in the lengths: the finalizers registration sends lists of any length here.
func heldAsOften(before, after []string) bool {
	held := make(map[string]int, len(before))
	for _, f := range before {
		held[f]++
	}
	for _, f := range after {
		if held[f] == 0 {
			return false
		}
		held[f]--
	}
	return true
}

// addsDependent reports whether a write names an owner its object did not name before: a
// CREATE that names one, or an update that adds one.
func addsDependent(req *admissionv1.AdmissionRequest, a Attempt) bool {
	if a.Verb != VerbUpdate {
		return len(a.Owners) > 0
	}
	var old struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	if err := json.Unmarshal(req.OldObject.Raw, &old); err != nil {
		// An update whose old object cannot be read is taken to add its owners.
		return len(a.Owners) > 0
	}
	after := make([]metav1.OwnerReference, 0, len(a.Owners))
	for _, ref := range a.Owners {
		after = append(after, metav1.OwnerReference{APIVersion: ref.APIVersion, Name: ref.Name, UID: ref.UID})
	}
	return AddsOwner(old.Metadata.OwnerReferences, after)
}

// AddsOwner reports whether after names an owner, by API version, name and UID, that before
// does not.
func AddsOwner(before, after []metav1.OwnerReference) bool {
	for _, ref := range after {
		known := false
		for _, prev := range before {
			known = known || (prev.APIVersion == ref.APIVersion && prev.Name == ref.Name && prev.UID == ref.UID)
		}
		if !known {
			return true
		}
	}
	return false
}

// observeDeletion ends the pending CREATEs of the object a DELETE carries: the API server
// read it from storage, so the CREATE that gave it its UID was stored. A dry run, a namespace
// of no environment, or a failure to read or write the record ends nothing.
func (cfg WebhookConfig) observeDeletion(ctx context.Context, req *admissionv1.AdmissionRequest) {
	if cfg.Evidence == nil || (req.DryRun != nil && *req.DryRun) {
		return
	}
	env, ok, err := cfg.Environment(ctx, req.Namespace)
	if err != nil || !ok {
		return
	}
	var old struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	if err := json.Unmarshal(req.OldObject.Raw, &old); err != nil || old.Metadata.UID == "" {
		return
	}
	r, err := cfg.Evidence.Get(ctx, env)
	if err != nil {
		return
	}
	for _, id := range r.PendingIDs() {
		a := r.Pending[id]
		if a.Verb == VerbCreate && a.UID == old.Metadata.UID && a.Namespace == req.Namespace {
			_ = cfg.Evidence.Resolve(ctx, env, Evidence{Attempt: id, Kind: EvidenceStoredUID, UID: old.Metadata.UID})
		}
	}
}

func deny(req *admissionv1.AdmissionRequest, message string) *admissionv1.AdmissionResponse {
	return &admissionv1.AdmissionResponse{UID: req.UID, Allowed: false, Result: &metav1.Status{
		Status: metav1.StatusFailure, Code: http.StatusForbidden, Reason: metav1.StatusReasonForbidden, Message: message,
	}}
}
