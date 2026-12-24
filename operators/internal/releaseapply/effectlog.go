// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/endpoints/request"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// Verbs of an effect, as the API server's audit log names them, with apply told apart from
// the other patches.
const (
	VerbCreate           = "create"
	VerbUpdate           = "update"
	VerbPatch            = "patch"
	VerbApply            = "apply"
	VerbDelete           = "delete"
	VerbDeleteCollection = "deletecollection"
)

// Outcome is what the answer to an effect says of it.
type Outcome string

const (
	// OutcomeStored: the API server answered 2xx, and the write is stored.
	OutcomeStored Outcome = "stored"
	// OutcomeRefused: a definite 4xx answer, and nothing of the write is stored.
	OutcomeRefused Outcome = "refused"
	// OutcomeIndeterminate: no answer, a 5xx or a 408. The write may be stored or not; only
	// a later read, or the audit log, tells.
	OutcomeIndeterminate Outcome = "indeterminate"
)

// Effect is one mutating request the operator sent to the API server, recorded at the
// transport every client of the operator shares, after its answer.
type Effect struct {
	Verb        string
	Resource    schema.GroupVersionResource
	Subresource string
	Namespace   string
	Name        string
	// PreconditionUID and PreconditionResourceVersion are what the write is conditional on:
	// the metadata it sent for an update, a patch or an apply, the preconditions of a delete.
	PreconditionUID             types.UID
	PreconditionResourceVersion string
	// Root is the OwnershipRoot the object hangs from, by the controller reference the
	// write sent, or the root itself for a write of an OwnershipRoot; "" when the write names
	// none.
	Root string
	// ReleaseUID and Revision are the release whose effects sent the write, from the
	// context (WithRelease); empty for a write outside a release's effects.
	ReleaseUID types.UID
	Revision   int64
	// Attempt is the barrier attempt the write was sent as, "" for a write that is not one.
	Attempt string
	// AuditID is the ID the API server logged the request under, from its answer.
	AuditID string
	Code    int
	Outcome Outcome
}

// EffectLog receives every effect once its answer, or the lack of one, is known. Record must
// not block: it runs on the request's goroutine.
type EffectLog interface {
	Record(Effect)
}

// EffectLogFunc is an EffectLog of one function.
type EffectLogFunc func(Effect)

// Record calls f.
func (f EffectLogFunc) Record(e Effect) { f(e) }

type releaseKey struct{}

type releaseRef struct {
	uid      types.UID
	revision int64
}

// WithRelease returns a context whose writes are recorded as effects of the release's
// revision.
func WithRelease(ctx context.Context, uid types.UID, revision int64) context.Context {
	return context.WithValue(ctx, releaseKey{}, releaseRef{uid: uid, revision: revision})
}

// RecordEffects makes every mutating request of cfg an Effect on log. Every client the
// operator writes with is built from one config passed through it, so no write of the
// operator escapes the log. Dry runs store nothing and are not effects. Call it before
// barrier.SendAuditIDs, so the log sits under the barrier's transport, next to the wire: a
// second request of one attempt, which that transport refuses to send, is then no effect.
func RecordEffects(cfg *rest.Config, log EffectLog) {
	previous := cfg.WrapTransport
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		if previous != nil {
			rt = previous(rt)
		}
		return effectTransport{next: rt, log: log}
	}
}

// requestInfo reads a request's verb and resource the way the API server does.
var requestInfo = &request.RequestInfoFactory{APIPrefixes: sets.NewString("api", "apis"), GrouplessAPIPrefixes: sets.NewString("api")}

type effectTransport struct {
	next http.RoundTripper
	log  EffectLog
}

// sentObject is what an effect reads of the body it sends: the metadata of an object, or the
// preconditions of DeleteOptions.
type sentObject struct {
	Metadata struct {
		Name            string                  `json:"name"`
		UID             types.UID               `json:"uid"`
		ResourceVersion string                  `json:"resourceVersion"`
		OwnerReferences []metav1.OwnerReference `json:"ownerReferences"`
	} `json:"metadata"`
	Preconditions *metav1.Preconditions `json:"preconditions"`
}

func (t effectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return t.next.RoundTrip(req)
	}
	if _, dry := req.URL.Query()["dryRun"]; dry {
		return t.next.RoundTrip(req)
	}
	info, err := requestInfo.NewRequestInfo(req)
	if err != nil || !info.IsResourceRequest {
		return t.next.RoundTrip(req)
	}
	e := Effect{
		Verb:        info.Verb,
		Resource:    schema.GroupVersionResource{Group: info.APIGroup, Version: info.APIVersion, Resource: info.Resource},
		Subresource: info.Subresource,
		Namespace:   info.Namespace,
		Name:        info.Name,
	}
	if e.Verb == VerbPatch && req.Header.Get("Content-Type") == "application/apply-patch+yaml" {
		e.Verb = VerbApply
	}
	if req.Body != nil && req.Body != http.NoBody {
		body, rerr := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if rerr != nil {
			return nil, rerr
		}
		req = req.Clone(req.Context())
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		read(&e, req.Header.Get("Content-Type"), body)
	}
	if r, ok := req.Context().Value(releaseKey{}).(releaseRef); ok {
		e.ReleaseUID, e.Revision = r.uid, r.revision
	}
	e.Attempt, _ = barrier.AttemptIDOf(req.Context())
	resp, err := t.next.RoundTrip(req)
	switch {
	case err != nil || resp == nil:
		e.Outcome = OutcomeIndeterminate
	default:
		e.Code, e.AuditID = resp.StatusCode, resp.Header.Get("Audit-Id")
		e.Outcome = outcomeOf(resp.StatusCode)
	}
	if e.AuditID == "" {
		// No answer: the ID the request was sent under, an attempt's own.
		e.AuditID = e.Attempt
	}
	t.log.Record(e)
	return resp, err
}

// read takes from the body of a write its name, its preconditions and its root. The typed
// clients send the built-in kinds as protobuf, everything else as JSON. A body that is
// neither one object nor DeleteOptions (a JSON patch) names none of them.
func read(e *Effect, contentType string, body []byte) {
	var sent sentObject
	if strings.HasPrefix(contentType, runtime.ContentTypeProtobuf) {
		obj, _, err := clientgoscheme.Codecs.UniversalDeserializer().Decode(body, nil, nil)
		if err != nil {
			return
		}
		if opts, ok := obj.(*metav1.DeleteOptions); ok {
			sent.Preconditions = opts.Preconditions
		} else if m, err := meta.Accessor(obj); err == nil {
			sent.Metadata.Name, sent.Metadata.UID, sent.Metadata.ResourceVersion = m.GetName(), m.GetUID(), m.GetResourceVersion()
			sent.Metadata.OwnerReferences = m.GetOwnerReferences()
		}
	} else if json.Unmarshal(body, &sent) != nil {
		return
	}
	if e.Name == "" {
		e.Name = sent.Metadata.Name
	}
	if p := sent.Preconditions; p != nil {
		if p.UID != nil {
			e.PreconditionUID = *p.UID
		}
		if p.ResourceVersion != nil {
			e.PreconditionResourceVersion = *p.ResourceVersion
		}
	} else {
		e.PreconditionUID, e.PreconditionResourceVersion = sent.Metadata.UID, sent.Metadata.ResourceVersion
	}
	if e.Resource.Group == loopruntimev1.GroupVersion.Group && e.Resource.Resource == "ownershiproots" {
		e.Root = e.Name
		return
	}
	for _, ref := range sent.Metadata.OwnerReferences {
		if ref.Controller != nil && *ref.Controller && ref.APIVersion == loopruntimev1.GroupVersion.String() && ref.Kind == "OwnershipRoot" {
			e.Root = ref.Name
		}
	}
}

// outcomeOf reads an answer as the barrier does (barrier.FromAnswer): 2xx and every 4xx but
// 408 are definite.
func outcomeOf(code int) Outcome {
	switch {
	case code >= 200 && code < 300:
		return OutcomeStored
	case code >= 400 && code < 500 && code != http.StatusRequestTimeout:
		return OutcomeRefused
	}
	return OutcomeIndeterminate
}

// LoggedEffects is the operator's EffectLog: each effect counted by verb, resource and
// outcome, and logged at debug verbosity.
func LoggedEffects(log logr.Logger) EffectLog {
	return EffectLogFunc(func(e Effect) {
		effects.WithLabelValues(e.Verb, e.Resource.GroupResource().String(), string(e.Outcome)).Inc()
		log.V(1).Info("effect", "verb", e.Verb, "resource", e.Resource.String(), "subresource", e.Subresource,
			"namespace", e.Namespace, "name", e.Name, "root", e.Root, "release", e.ReleaseUID, "revision", e.Revision,
			"attempt", e.Attempt, "auditID", e.AuditID, "code", e.Code, "outcome", e.Outcome)
	})
}
