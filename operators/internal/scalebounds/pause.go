// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalebounds

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

const (
	// PauseFenceLabel is set on a Deployment by the write that certifies its pause, to the
	// resourceVersion that write was conditional on.
	PauseFenceLabel = "runtime.getloopscale.com/pause-fence"
	// FloorFenceLabel is set on a Deployment by the write that certifies its floor, to
	// FloorFenceValue of the floor and the resourceVersion that write was conditional on.
	FloorFenceLabel = "runtime.getloopscale.com/floor-fence"
	// FenceManager holds the label of the certifying write once the certification ends.
	FenceManager = "loop-cell-operator-scale-fence"
)

// FloorFenceValue is the value of FloorFenceLabel for floor on the read at version.
func FloorFenceValue(floor int32, version string) string {
	return strconv.Itoa(int(floor)) + "." + version
}

// NotCertifiedError says a pause or a floor cannot be certified yet; the caller reads again
// later.
type NotCertifiedError struct {
	// What is certified: "pause" (the default) or "floor".
	Namespace, Target, What, Reason string
}

func (e *NotCertifiedError) Error() string {
	certified := e.What
	if certified == "" {
		certified = "pause"
	}
	return fmt.Sprintf("scalebounds: the %s of %s/%s is not certified: %s", certified, e.Namespace, e.Target, e.Reason)
}

// Pause pauses the workloads of one environment at zero replicas and certifies it.
type Chain struct {
	// Writer sends the operator's writes through the barrier.
	Writer *barrier.Writer
	// Reader reads from the API server, never from a cache.
	Reader client.Reader
	// Registration is the ValidatingWebhookConfiguration that holds the guard, and Guard the
	// webhooks it must hold: Webhooks at the operator's address.
	Registration string
	Guard        []admissionregistrationv1.ValidatingWebhook
}

// Pause pauses the workload named target at zero replicas through its canonical ScaledObject.
func (p Chain) Pause(ctx context.Context, namespace, target string) error {
	so, err := ScaledObjectOf(ctx, p.Reader, namespace, target)
	if err != nil {
		return fmt.Errorf("scalebounds: %w", err)
	}
	if so == nil {
		return fmt.Errorf("scalebounds: deployment %s/%s has no ScaledObject %s", namespace, target, ScaledObjectName(target))
	}
	if err := targets(so, target); err != nil {
		return err
	}
	annotations := so.GetAnnotations()
	if annotations[PausedReplicasAnnotation] == "0" {
		return nil
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[PausedReplicasAnnotation] = "0"
	so.SetAnnotations(annotations)
	if _, err := p.Writer.Update(ctx, so); err != nil {
		return fmt.Errorf("scalebounds: pause ScaledObject %s/%s: %w", namespace, so.GetName(), err)
	}
	return nil
}

// CertifyPause certifies the pause of the workload named target:
//   - the guard is registered as Guard describes, and refuses a change of the Deployment's
//     replicas off zero (a dry run), so it answers for that namespace;
//   - one read of the ScaledObject shows it targets the Deployment, paused at zero, and KEDA
//     reports Paused=True;
//   - the Deployment's scale, read after the Deployment, is at zero.
//
// It then writes the Deployment conditional on the read that saw zero, and checks the write
// moved its resourceVersion: an autoscaler write admitted before the pause carries an older
// one, conflicts, and its retry goes through the guard, which refuses it. A NotCertifiedError
// means a condition does not hold yet.
func (p Chain) CertifyPause(ctx context.Context, namespace, target string) error {
	if err := Installed(ctx, p.Reader, p.Registration, p.Guard); err != nil {
		return err
	}
	notYet := func(format string, args ...any) error {
		return &NotCertifiedError{Namespace: namespace, Target: target, Reason: fmt.Sprintf(format, args...)}
	}
	so, err := ScaledObjectOf(ctx, p.Reader, namespace, target)
	if err != nil {
		return fmt.Errorf("scalebounds: %w", err)
	}
	if so == nil {
		return notYet("there is no ScaledObject %s", ScaledObjectName(target))
	}
	if err := targets(so, target); err != nil {
		return err
	}
	count, paused, err := pausedCount(so)
	if err != nil {
		return fmt.Errorf("scalebounds: %w", err)
	}
	if !paused || count != 0 {
		return notYet("ScaledObject %s is not paused at zero", so.GetName())
	}
	if ok, err := pausedCondition(so); err != nil {
		return err
	} else if !ok {
		return notYet("KEDA does not report ScaledObject %s Paused=True", so.GetName())
	}
	dep := &appsv1.Deployment{}
	if err := p.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: target}, dep); err != nil {
		return fmt.Errorf("scalebounds: read deployment %s/%s: %w", namespace, target, err)
	}
	if dep.DeletionTimestamp != nil {
		return notYet("deployment %s is being deleted", target)
	}
	if err := p.fence(ctx, dep, "pause", PauseFenceLabel, dep.ResourceVersion, func(n int32) bool { return n == 0 }, 1); err != nil {
		return err
	}
	return p.unchanged(ctx, so, target, "pause")
}

// CertifyFloor certifies the floor of the workload named target under the current
// configuration of its canonical ScaledObject, after a change of that configuration (a mode
// change). The floor is the lower bound of BoundsOf. It is certified only once the Deployment
// has that capacity:
//   - the guard is registered as Guard describes, and refuses a change of the replicas to one
//     below the floor (a dry run);
//   - the ScaledObject targets the Deployment and is neither paused nor being deleted;
//   - the Deployment's scale, read after the Deployment, is at the floor or above.
//
// It then writes the Deployment conditional on that read and checks the write moved its
// resourceVersion: an autoscaler write decided under the older configuration and admitted
// before the change carries an older one, conflicts, and its retry meets the current bounds.
// A floor of zero needs no certification. A NotCertifiedError means a condition does not hold
// yet.
func (p Chain) CertifyFloor(ctx context.Context, namespace, target string) (int32, error) {
	if err := Installed(ctx, p.Reader, p.Registration, p.Guard); err != nil {
		return 0, err
	}
	notYet := func(format string, args ...any) error {
		return &NotCertifiedError{Namespace: namespace, Target: target, What: "floor", Reason: fmt.Sprintf(format, args...)}
	}
	so, err := ScaledObjectOf(ctx, p.Reader, namespace, target)
	if err != nil {
		return 0, fmt.Errorf("scalebounds: %w", err)
	}
	if so == nil {
		return 0, notYet("there is no ScaledObject %s", ScaledObjectName(target))
	}
	if err := targets(so, target); err != nil {
		return 0, err
	}
	b, ok, err := BoundsOf(so)
	if err != nil {
		return 0, fmt.Errorf("scalebounds: %w", err)
	}
	if !ok {
		return 0, notYet("ScaledObject %s is being deleted", so.GetName())
	}
	if b.Paused {
		return 0, notYet("ScaledObject %s is paused", so.GetName())
	}
	if b.Min == 0 {
		return 0, nil
	}
	dep := &appsv1.Deployment{}
	if err := p.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: target}, dep); err != nil {
		return 0, fmt.Errorf("scalebounds: read deployment %s/%s: %w", namespace, target, err)
	}
	if dep.DeletionTimestamp != nil {
		return 0, notYet("deployment %s is being deleted", target)
	}
	floor := b.Min
	if err := p.fence(ctx, dep, "floor", FloorFenceLabel, FloorFenceValue(floor, dep.ResourceVersion),
		func(n int32) bool { return n >= floor }, floor-1); err != nil {
		return 0, err
	}
	if err := p.unchanged(ctx, so, target, "floor"); err != nil {
		return 0, err
	}
	return floor, nil
}

// unchanged checks that the ScaledObject read at the start of a certification is still the
// stored one, by UID and resourceVersion, after its conditional write: the guard enforced its
// bounds over the whole certification, so every write stored since meets them.
func (p Chain) unchanged(ctx context.Context, read *unstructured.Unstructured, target, certified string) error {
	now, err := ScaledObjectOf(ctx, p.Reader, read.GetNamespace(), target)
	if err != nil {
		return fmt.Errorf("scalebounds: %w", err)
	}
	if now == nil || now.GetUID() != read.GetUID() || now.GetResourceVersion() != read.GetResourceVersion() {
		return &NotCertifiedError{Namespace: read.GetNamespace(), Target: target, What: certified,
			Reason: fmt.Sprintf("ScaledObject %s changed during the certification", read.GetName())}
	}
	return nil
}

// fence ends the writes of dep's replicas admitted before a change of its ScaledObject. The
// probe reads the scale after dep was read and requires capacity(replicas): a write conditional
// on the read of dep is stored only if the Deployment did not move since, so the replicas held
// then. It then writes dep (Fence), with label set to value, conditional on that read.
func (p Chain) fence(ctx context.Context, dep *appsv1.Deployment, certified, label, value string, capacity func(int32) bool, probe int32) error {
	if err := p.guarded(ctx, dep, certified, capacity, probe); err != nil {
		return err
	}
	if err := Fence(ctx, p.Writer, dep, certified, label, value); err != nil {
		return err
	}
	// What the write stored is what is certified: a mutating webhook may have applied it to
	// replicas other than the ones read.
	if dep.Spec.Replicas == nil || !capacity(*dep.Spec.Replicas) {
		return &NotCertifiedError{Namespace: dep.Namespace, Target: dep.Name, What: certified,
			Reason: fmt.Sprintf("the certifying write of deployment %s stored replicas outside the %s", dep.Name, certified)}
	}
	return nil
}

// Fence is the certifying write of a certification: it writes dep as read, with label set to
// value, conditional on that read, and checks the write moved the resourceVersion. The field
// is a label because the API server bumps a Deployment's generation when its spec or its
// annotations change, and never for its labels: a certifying write that moved the generation
// would start a rollout observation the health read after it waits out, and the next pass
// would certify, and write, again. Once stored, the write's entry goes to FenceManager, which
// no apply of the revision's objects releases, so the next apply leaves the label in place and
// writes nothing. dep holds what the certifying write stored. A conflict is a
// NotCertifiedError of certified.
func Fence(ctx context.Context, w *barrier.Writer, dep *appsv1.Deployment, certified, label, value string) error {
	read, uid := dep.ResourceVersion, dep.UID
	if dep.Labels == nil {
		dep.Labels = map[string]string{}
	}
	dep.Labels[label] = value
	id, err := w.Update(ctx, dep)
	if err != nil {
		if apierrors.IsConflict(err) {
			return &NotCertifiedError{Namespace: dep.Namespace, Target: dep.Name, What: certified,
				Reason: fmt.Sprintf("deployment %s moved after the read of its replicas", dep.Name)}
		}
		return fmt.Errorf("scalebounds: certifying write of deployment %s/%s: %w", dep.Namespace, dep.Name, err)
	}
	// An update that changes nothing is answered without a write, at the same resourceVersion,
	// and would leave an attempt admitted before the change storable.
	if dep.UID != uid || dep.ResourceVersion == "" || dep.ResourceVersion == read {
		return fmt.Errorf("scalebounds: the certifying write of deployment %s/%s did not move its resourceVersion %s", dep.Namespace, dep.Name, read)
	}
	ref := &unstructured.Unstructured{}
	ref.SetGroupVersionKind(appsv1.SchemeGroupVersion.WithKind("Deployment"))
	ref.SetNamespace(dep.Namespace)
	ref.SetName(dep.Name)
	if err := w.HandBack(ctx, ref, FenceManager, barrier.OnlyAttempt(id), barrier.Follows(uid, dep.ResourceVersion)); err != nil {
		return fmt.Errorf("scalebounds: hand the certifying write of deployment %s/%s to %s: %w", dep.Namespace, dep.Name, FenceManager, err)
	}
	return nil
}

// guarded checks that the guard answers for dep's namespace: dep's scale must hold
// capacity(replicas), and a dry-run change of its replicas to probe, outside the bounds, must
// be refused by the guard, and by nothing else.
func (p Chain) guarded(ctx context.Context, dep *appsv1.Deployment, certified string, capacity func(int32) bool, probe int32) error {
	scale := &autoscalingv1.Scale{}
	if err := p.Writer.Client.SubResource("scale").Get(ctx, dep, scale); err != nil {
		return fmt.Errorf("scalebounds: read the scale of deployment %s/%s: %w", dep.Namespace, dep.Name, err)
	}
	if !capacity(scale.Spec.Replicas) {
		return &NotCertifiedError{Namespace: dep.Namespace, Target: dep.Name, What: certified, Reason: fmt.Sprintf("deployment %s has %d replicas", dep.Name, scale.Spec.Replicas)}
	}
	scale.Spec.Replicas = probe
	err := p.Writer.Client.SubResource("scale").Update(ctx, dep, client.WithSubResourceBody(scale), client.DryRunAll)
	// The API server starts the message of a webhook's refusal with the webhook's name; another
	// webhook's message may quote the guard, after its own name.
	var status apierrors.APIStatus
	if apierrors.IsForbidden(err) && errors.As(err, &status) &&
		strings.HasPrefix(status.Status().Message, fmt.Sprintf("admission webhook %q denied the request", WebhookName)) {
		return nil
	}
	if apierrors.IsConflict(err) {
		return &NotCertifiedError{Namespace: dep.Namespace, Target: dep.Name, What: certified, Reason: "the scale moved during the guard's probe"}
	}
	return fmt.Errorf("scalebounds: the guard does not answer for deployment %s/%s: a dry-run write of %d replicas got %v", dep.Namespace, dep.Name, probe, err)
}

// pausedCondition reads KEDA's Paused condition.
func pausedCondition(so *unstructured.Unstructured) (bool, error) {
	conditions, _, err := unstructured.NestedSlice(so.Object, "status", "conditions")
	if err != nil {
		return false, fmt.Errorf("scalebounds: ScaledObject %s/%s: %w", so.GetNamespace(), so.GetName(), err)
	}
	for _, c := range conditions {
		m, ok := c.(map[string]any)
		if ok && m["type"] == "Paused" {
			return m["status"] == string(metav1.ConditionTrue), nil
		}
	}
	return false, nil
}

// targets checks that so scales the Deployment named target.
func targets(so *unstructured.Unstructured, target string) error {
	ref, _, err := unstructured.NestedStringMap(so.Object, "spec", "scaleTargetRef")
	if err != nil || ref["name"] != target ||
		(ref["kind"] != "" && ref["kind"] != "Deployment") || (ref["apiVersion"] != "" && ref["apiVersion"] != "apps/v1") {
		return fmt.Errorf("scalebounds: ScaledObject %s/%s does not target deployment %s", so.GetNamespace(), so.GetName(), target)
	}
	return nil
}

// Installed checks that the configuration named registration holds the webhooks of want as
// they are: the same address, rules, namespaces and conditions, failing closed. The CA bundle
// is left out: it rotates with the operator's serving certificate.
func Installed(ctx context.Context, reader client.Reader, registration string, want []admissionregistrationv1.ValidatingWebhook) error {
	if registration == "" || len(want) == 0 {
		return errors.New("scalebounds: no registration of the guard is configured")
	}
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	if err := reader.Get(ctx, client.ObjectKey{Name: registration}, cfg); err != nil {
		return fmt.Errorf("scalebounds: read the guard's registration %s: %w", registration, err)
	}
	for _, w := range want {
		found := false
		for _, got := range cfg.Webhooks {
			if got.Name != w.Name {
				continue
			}
			found = true
			if got.FailurePolicy == nil || *got.FailurePolicy != admissionregistrationv1.Fail {
				return fmt.Errorf("scalebounds: webhook %s of %s does not fail closed", w.Name, registration)
			}
			if !equality.Semantic.DeepEqual(got.Rules, w.Rules) || !equality.Semantic.DeepEqual(got.NamespaceSelector, w.NamespaceSelector) {
				return fmt.Errorf("scalebounds: webhook %s of %s does not select what the guard needs", w.Name, registration)
			}
			if !sameConditions(got.MatchConditions, w.MatchConditions) || (got.ObjectSelector != nil && (len(got.ObjectSelector.MatchLabels) > 0 || len(got.ObjectSelector.MatchExpressions) > 0)) {
				return fmt.Errorf("scalebounds: webhook %s of %s narrows the writes it sees", w.Name, registration)
			}
			if !equality.Semantic.DeepEqual(got.ClientConfig.URL, w.ClientConfig.URL) || !equality.Semantic.DeepEqual(service(got.ClientConfig.Service), service(w.ClientConfig.Service)) {
				return fmt.Errorf("scalebounds: webhook %s of %s sends its requests elsewhere than the guard", w.Name, registration)
			}
		}
		if !found {
			return fmt.Errorf("scalebounds: %s does not register webhook %s", registration, w.Name)
		}
	}
	return nil
}

// CreateRoot creates a root's Deployment and its canonical ScaledObject, through AtCreate. The
// Deployment goes first, because KEDA's admission reads the target of a ScaledObject with a
// CPU or memory trigger. Until the ScaledObject exists, the guard keeps the replicas the
// Deployment was created with; a ScaledObject of the same name already there is refused. While
// the environment is paused, the ScaledObject must be stored paused at zero, as sent.
func (p Chain) CreateRoot(ctx context.Context, dep *appsv1.Deployment, so *unstructured.Unstructured, paused bool) error {
	if err := AtCreate(dep, so, paused); err != nil {
		return err
	}
	existing, err := ScaledObjectOf(ctx, p.Reader, so.GetNamespace(), dep.Name)
	if err != nil {
		return fmt.Errorf("scalebounds: %w", err)
	}
	if existing != nil {
		return fmt.Errorf("scalebounds: ScaledObject %s/%s already exists", existing.GetNamespace(), existing.GetName())
	}
	if _, err := p.Writer.Create(ctx, dep); err != nil {
		return fmt.Errorf("scalebounds: create deployment %s/%s: %w", dep.Namespace, dep.Name, err)
	}
	// dep is now the Deployment as stored: a mutating webhook may have changed it.
	if paused && (dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0) {
		return fmt.Errorf("scalebounds: deployment %s/%s was stored above the paused count", dep.Namespace, dep.Name)
	}
	if _, err := p.Writer.Create(ctx, so); err != nil {
		return fmt.Errorf("scalebounds: create ScaledObject %s/%s: %w", so.GetNamespace(), so.GetName(), err)
	}
	if count, ok, err := pausedCount(so); paused && (err != nil || !ok || count != 0) {
		return fmt.Errorf("scalebounds: ScaledObject %s/%s was stored without the pause it was sent with", so.GetNamespace(), so.GetName())
	}
	// Before its ScaledObject existed, the Deployment could be deleted and created again. From
	// here the guard keeps the one that is there: it must be the one created above.
	stored := &appsv1.Deployment{}
	if err := p.Reader.Get(ctx, client.ObjectKeyFromObject(dep), stored); err != nil {
		return fmt.Errorf("scalebounds: read deployment %s/%s: %w", dep.Namespace, dep.Name, err)
	}
	if stored.UID != dep.UID {
		return fmt.Errorf("scalebounds: deployment %s/%s was replaced before its ScaledObject was created", dep.Namespace, dep.Name)
	}
	return nil
}

// service is ref with the port the API server stores when none is given.
func service(ref *admissionregistrationv1.ServiceReference) *admissionregistrationv1.ServiceReference {
	if ref == nil || ref.Port != nil {
		return ref
	}
	out := ref.DeepCopy()
	port := int32(443)
	out.Port = &port
	return out
}

// AtCreate prepares a root's Deployment and its canonical ScaledObject for their CREATE.
// While the environment is paused, the root starts paused: the ScaledObject at zero and the
// Deployment at zero replicas, so no pod of it starts before KEDA reads the pause. The
// Deployment's replicas are set in the CREATE only; the operator's later writes leave them to
// the autoscaler.
func AtCreate(dep *appsv1.Deployment, so *unstructured.Unstructured, paused bool) error {
	if so.GroupVersionKind() != ScaledObjectGVK || so.GetName() != ScaledObjectName(dep.Name) || so.GetNamespace() != dep.Namespace {
		return fmt.Errorf("scalebounds: %s %s/%s is not the canonical ScaledObject of deployment %s/%s",
			so.GetKind(), so.GetNamespace(), so.GetName(), dep.Namespace, dep.Name)
	}
	if err := targets(so, dep.Name); err != nil {
		return err
	}
	// Refused before the Deployment exists: a Deployment whose ScaledObject cannot be admitted
	// would keep its replicas for good.
	if len(so.GetName()) > maxScaledObjectName {
		return fmt.Errorf("scalebounds: ScaledObject %s/%s has a name of %d characters; KEDA reconciles at most %d, so deployment %s needs a shorter name",
			so.GetNamespace(), so.GetName(), len(so.GetName()), maxScaledObjectName, dep.Name)
	}
	if !paused {
		return nil
	}
	zero := int32(0)
	dep.Spec.Replicas = &zero
	annotations := so.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[PausedReplicasAnnotation] = "0"
	so.SetAnnotations(annotations)
	return nil
}

// sameConditions is whether a registration holds exactly the match conditions the guard
// declares: one more narrows the writes it sees.
func sameConditions(got, want []admissionregistrationv1.MatchCondition) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
