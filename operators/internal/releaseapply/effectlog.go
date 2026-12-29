// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/go-logr/logr"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metainternalversionscheme "k8s.io/apimachinery/pkg/apis/meta/internalversion/scheme"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/endpoints/request"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	sigsjson "sigs.k8s.io/json"
	"sigs.k8s.io/yaml"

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
	// OutcomeIndeterminate: no answer, a 5xx, a 408, or an error to a delete of a
	// collection, which the API server does not run as one step. The write may be stored in
	// whole or in part; only a later read, or the audit log, tells.
	OutcomeIndeterminate Outcome = "indeterminate"
)

// Effect is one mutating request the operator sent to the API server, recorded at the
// transport every client of the operator shares, after its answer.
type Effect struct {
	Verb        string
	Resource    schema.GroupVersionResource
	Subresource string
	// Namespace is empty for a cluster-scoped object, a Namespace included.
	Namespace string
	Name      string
	// PreconditionUID and PreconditionResourceVersion are what the write is conditional on:
	// the metadata an update, a patch or an apply sends, the test operations of a JSON patch,
	// the preconditions of a delete or of an eviction. A create has none.
	PreconditionUID             types.UID
	PreconditionResourceVersion string
	// Root is the OwnershipRoot the object hangs from, by the controller reference the
	// write sends, or the root itself for a write of an OwnershipRoot; "" when the write names
	// none.
	Root string
	// ReleaseUID and Revision are the release whose effects sent the write, from the
	// context (WithRelease); empty for a write outside a release's effects.
	ReleaseUID types.UID
	Revision   int64
	// Attempt is the barrier attempt the write was sent as, "" for a write that is not one.
	Attempt string
	// AuditID is the ID the API server logged the request under: from its answer, or the ID
	// it was sent under when no answer came.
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

// ErrUnrecordable is a mutating request the effect log cannot read, refused before it is
// sent: a write the log could not account for would escape it.
var ErrUnrecordable = errors.New("releaseapply: the effect log cannot read the write")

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
// operator escapes the log. The log sits next to the wire, under every transport cfg already
// wraps or wraps later (barrier.SendAuditIDs included), so a request any of them sends again
// is one more effect, and one they refuse to send is none. Dry runs store nothing and are not
// effects.
func RecordEffects(cfg *rest.Config, log EffectLog) error {
	base, _, err := rest.DefaultServerUrlFor(cfg)
	if err != nil {
		return fmt.Errorf("releaseapply: the server URL of the effect log: %w", err)
	}
	prefix := strings.TrimSuffix(base.Path, "/")
	previous := cfg.WrapTransport
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		var out http.RoundTripper = effectTransport{next: rt, log: log, prefix: prefix}
		if previous != nil {
			out = previous(out)
		}
		return out
	}
	return nil
}

// requestInfo reads a request's verb and resource the way the API server does.
var requestInfo = &request.RequestInfoFactory{APIPrefixes: sets.NewString("api", "apis"), GrouplessAPIPrefixes: sets.NewString("api")}

type effectTransport struct {
	next   http.RoundTripper
	log    EffectLog
	prefix string
}

// Media types of the bodies the effect log reads.
const (
	mediaJSON           = "application/json"
	mediaMergePatch     = "application/merge-patch+json"
	mediaStrategicPatch = "application/strategic-merge-patch+json"
	mediaJSONPatch      = "application/json-patch+json"
	mediaApplyYAML      = "application/apply-patch+yaml"
)

func (t effectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return t.next.RoundTrip(req)
	}
	e, dry, err := t.effectOf(req)
	if err != nil {
		// A RoundTripper closes the body of a request it does not send.
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("%w: %s %s: %w", ErrUnrecordable, req.Method, req.URL.Path, err)
	}
	if dry {
		return t.next.RoundTrip(req)
	}
	resp, err := t.next.RoundTrip(req)
	switch {
	case err != nil || resp == nil:
		e.Outcome = OutcomeIndeterminate
	default:
		e.Code, e.AuditID = resp.StatusCode, resp.Header.Get("Audit-Id")
		e.Outcome = outcomeOf(resp.StatusCode)
		if e.Verb == VerbDeleteCollection && e.Outcome == OutcomeRefused {
			e.Outcome = OutcomeIndeterminate
		}
	}
	if e.AuditID == "" {
		// No answer: the ID the request was sent under, an attempt's own.
		e.AuditID = req.Header.Get("Audit-ID")
	}
	t.log.Record(e)
	return resp, err
}

// effectOf reads the effect a request is, before it is sent, and whether it is a dry run.
func (t effectTransport) effectOf(req *http.Request) (Effect, bool, error) {
	parsed := req.Clone(req.Context())
	path := req.URL.Path
	if t.prefix != "" {
		if !strings.HasPrefix(path, t.prefix+"/") {
			return Effect{}, false, fmt.Errorf("the path is not under the server's %s", t.prefix)
		}
		parsed.URL.Path = strings.TrimPrefix(path, t.prefix)
	}
	info, err := requestInfo.NewRequestInfo(parsed)
	if err != nil {
		return Effect{}, false, err
	}
	if !info.IsResourceRequest {
		return Effect{}, false, errors.New("not a request for a resource")
	}
	e := Effect{
		Verb:        info.Verb,
		Resource:    schema.GroupVersionResource{Group: info.APIGroup, Version: info.APIVersion, Resource: info.Resource},
		Subresource: info.Subresource,
		Namespace:   info.Namespace,
		Name:        info.Name,
	}
	namespaceObject := e.Resource.Group == "" && e.Resource.Resource == "namespaces"
	if namespaceObject {
		// The API server reads /api/v1/namespaces/foo as the namespace foo of itself.
		e.Namespace = ""
	}
	media := ""
	if ct := req.Header.Get("Content-Type"); ct != "" {
		if media, _, err = mime.ParseMediaType(ct); err != nil {
			return Effect{}, false, fmt.Errorf("content type %q: %w", ct, err)
		}
	}
	if e.Verb == VerbPatch && media == mediaApplyYAML {
		e.Verb = VerbApply
	}
	var body []byte
	if req.Body != nil && req.Body != http.NoBody {
		// A copy of the body, never the body itself: the request goes out as it came.
		if req.GetBody == nil {
			return Effect{}, false, errors.New("the body cannot be read again")
		}
		rc, err := req.GetBody()
		if err != nil {
			return Effect{}, false, err
		}
		body, err = io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			return Effect{}, false, err
		}
	}
	deleting := e.Verb == VerbDelete || e.Verb == VerbDeleteCollection || e.Subresource == "eviction"
	sent, err := decode(media, body, e.Verb == VerbDelete || e.Verb == VerbDeleteCollection)
	if err != nil {
		return Effect{}, false, err
	}
	if deleting && sent.options == nil && e.Subresource != "eviction" {
		// A delete takes its options from the body, and from the query only without one.
		opts := &metav1.DeleteOptions{}
		if err := metainternalversionscheme.ParameterCodec.DecodeParameters(req.URL.Query(), metav1.SchemeGroupVersion, opts); err != nil {
			return Effect{}, false, fmt.Errorf("the options of the delete: %w", err)
		}
		sent.options = opts
	}
	dry := req.URL.Query().Get("dryRun") != ""
	if deleting && sent.options != nil {
		dry = len(sent.options.DryRun) > 0
	}
	if e.Name == "" {
		if sent.generateName != "" && sent.name == "" {
			return Effect{}, false, errors.New("a create names its object: the effect of a generated name is not known before the answer")
		}
		e.Name = sent.name
	}
	switch {
	case deleting:
		if p := sent.options; p != nil && p.Preconditions != nil {
			if p.Preconditions.UID != nil {
				e.PreconditionUID = *p.Preconditions.UID
			}
			if p.Preconditions.ResourceVersion != nil {
				e.PreconditionResourceVersion = *p.Preconditions.ResourceVersion
			}
		}
	case e.Verb != VerbCreate:
		e.PreconditionUID, e.PreconditionResourceVersion = sent.uid, sent.resourceVersion
	}
	if e.Resource.Group == loopruntimev1.GroupVersion.Group && e.Resource.Resource == "ownershiproots" {
		e.Root = e.Name
	} else {
		e.Root = sent.root
	}
	if r, ok := req.Context().Value(releaseKey{}).(releaseRef); ok {
		e.ReleaseUID, e.Revision = r.uid, r.revision
	}
	e.Attempt, _ = barrier.AttemptIDOf(req.Context())
	return e, dry, nil
}

// sent is what an effect reads of the body of a write.
type sent struct {
	name, generateName string
	uid                types.UID
	resourceVersion    string
	root               string
	options            *metav1.DeleteOptions
}

// decode reads a body by its media type; the body of a delete is its DeleteOptions. A media
// type the log does not know is refused: what it would carry could not be told.
func decode(media string, body []byte, options bool) (sent, error) {
	var s sent
	if len(body) == 0 {
		return s, nil
	}
	switch media {
	case runtime.ContentTypeProtobuf:
		return decodeProtobuf(body)
	case mediaJSONPatch:
		var ops []struct {
			Op    string `json:"op"`
			Path  string `json:"path"`
			Value any    `json:"value"`
		}
		if err := json.Unmarshal(body, &ops); err != nil {
			return s, err
		}
		for _, op := range ops {
			v, _ := op.Value.(string)
			switch {
			case op.Op == "test" && op.Path == "/metadata/uid":
				s.uid = types.UID(v)
			case op.Op == "test" && op.Path == "/metadata/resourceVersion":
				s.resourceVersion = v
			}
		}
		return s, nil
	case mediaApplyYAML:
		j, err := yaml.YAMLToJSON(body)
		if err != nil {
			return s, err
		}
		body = j
	case mediaJSON, mediaMergePatch, mediaStrategicPatch:
	default:
		return s, fmt.Errorf("media type %q", media)
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return s, err
	}
	if options {
		return s, decodeOptions(&s, obj)
	}
	if opts, ok := obj["deleteOptions"].(map[string]any); ok && obj["kind"] == "Eviction" {
		if err := decodeOptions(&s, opts); err != nil {
			return s, err
		}
	}
	md, _ := obj["metadata"].(map[string]any)
	s.name, _ = md["name"].(string)
	s.generateName, _ = md["generateName"].(string)
	uid, _ := md["uid"].(string)
	s.uid = types.UID(uid)
	s.resourceVersion, _ = md["resourceVersion"].(string)
	refs, _ := md["ownerReferences"].([]any)
	for _, r := range refs {
		ref, _ := r.(map[string]any)
		// A strategic merge patch removes an entry it marks with $patch.
		if _, directive := ref["$patch"]; directive {
			continue
		}
		if ref["controller"] == true && ref["apiVersion"] == loopruntimev1.GroupVersion.String() && ref["kind"] == "OwnershipRoot" {
			s.root, _ = ref["name"].(string)
		}
	}
	return s, nil
}

func decodeOptions(s *sent, obj map[string]any) error {
	raw, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	s.options = &metav1.DeleteOptions{}
	// The API server reads field names in their exact case: "DryRun" is no dry run.
	return sigsjson.UnmarshalCaseSensitivePreserveInts(raw, s.options)
}

func decodeProtobuf(body []byte) (sent, error) {
	var s sent
	obj, _, err := clientgoscheme.Codecs.UniversalDeserializer().Decode(body, nil, nil)
	if err != nil {
		return s, err
	}
	switch o := obj.(type) {
	case *metav1.DeleteOptions:
		s.options = o
		return s, nil
	case *policyv1.Eviction:
		s.name, s.options = o.Name, o.DeleteOptions
		return s, nil
	}
	m, err := meta.Accessor(obj)
	if err != nil {
		return s, err
	}
	s.name, s.generateName, s.uid, s.resourceVersion = m.GetName(), m.GetGenerateName(), m.GetUID(), m.GetResourceVersion()
	for _, ref := range m.GetOwnerReferences() {
		if ref.Controller != nil && *ref.Controller && ref.APIVersion == loopruntimev1.GroupVersion.String() && ref.Kind == "OwnershipRoot" {
			s.root = ref.Name
		}
	}
	return s, nil
}

// outcomeOf reads an answer by its code: 2xx and every 4xx but 408 are definite. The barrier
// also ends an attempt on the admission chain's 500 (barrier.FromAnswer), which only the whole
// status tells from another 500: the code alone leaves it indeterminate here.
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
