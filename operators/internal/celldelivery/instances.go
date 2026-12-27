// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// InstanceLabel marks the pods of one workload instance, and the selectors that pick them:
// two instances of a workload run side by side, and a Service or a PodDisruptionBudget of
// one never selects the pods of the other.
const InstanceLabel = "runtime.getloopscale.com/instance"

// instanceSuffixLength is the length of the suffix an instance name adds to the base name:
// a hyphen and 8 hex digits.
const instanceSuffixLength = 9

// MaxInstanceBaseName is the longest base name whose instance name stays a DNS label. The API's
// renderer refuses longer ones; the cell checks every instance name it gives, a ScaledObject's
// included, which derives from its Deployment's.
const MaxInstanceBaseName = validation.DNS1123LabelMaxLength - instanceSuffixLength

// InstanceName is the name an object of base name gets under the root of the environment's
// record named root: a revision that keeps a root keeps its objects' names, and one that
// gets a root of its own gets names no other root uses.
func InstanceName(base, root string) string {
	return base + "-" + InstanceID(root)
}

// InstanceID is the 8 hex digits that tell the instances of a root apart: the suffix of its
// objects' names and the value of InstanceLabel on its pods.
func InstanceID(root string) string {
	sum := sha256.Sum256([]byte(root))
	return hex.EncodeToString(sum[:4])
}

// Placement is where the roots of a snapshot run in the cell.
type Placement struct {
	// Roots maps each root of the snapshot to the root of the environment's record it runs
	// under.
	Roots map[string]string
	// Serving maps each workload root of the snapshot to the root of the record whose
	// Service the routes lead to: the confirmed instance until the promotion, the candidate's
	// on the first deploy.
	Serving map[string]string
}

// Kinds, by group and kind.
var (
	kindDeployment       = schema.GroupKind{Group: "apps", Kind: "Deployment"}
	kindService          = schema.GroupKind{Kind: "Service"}
	kindPDB              = schema.GroupKind{Group: "policy", Kind: "PodDisruptionBudget"}
	kindScaledObject     = schema.GroupKind{Group: "keda.sh", Kind: "ScaledObject"}
	kindInterceptorRoute = schema.GroupKind{Group: "http.keda.sh", Kind: "InterceptorRoute"}
	kindIngressRoute     = schema.GroupKind{Group: "traefik.io", Kind: "IngressRoute"}
	kindMiddleware       = schema.GroupKind{Group: "traefik.io", Kind: "Middleware"}
	kindAnalysisTemplate = schema.GroupKind{Group: "argoproj.io", Kind: "AnalysisTemplate"}
	kindCertificate      = schema.GroupKind{Group: "cert-manager.io", Kind: "Certificate"}
	kindExternalSecret   = schema.GroupKind{Group: "external-secrets.io", Kind: "ExternalSecret"}
)

// pinnedSecretInfix joins a workload's Deployment name and a secret version in the name of the
// ExternalSecret of that version, and of the Secret it writes: <deployment>-secrets-<version>
// (api/internal/manifests, pinnedSecretName). The cell's admission holds a Deployment to
// mounting only Secrets of that form, so the cell keeps it under the Deployment's instance.
const pinnedSecretInfix = "-secrets-"

// instanceKinds are the kinds each unit may hold, and whether the cell names them per root.
// A Certificate keeps its name: a new one would issue the certificate again, and the issuer
// limits duplicates. A component root's objects keep theirs: the renderer puts none there.
var instanceKinds = map[loopruntimev1.OwnershipUnit]map[schema.GroupKind]bool{
	loopruntimev1.OwnershipUnitWorkload: {kindDeployment: true, kindService: true, kindPDB: true, kindScaledObject: true,
		kindExternalSecret: true},
	loopruntimev1.OwnershipUnitRoutes: {kindIngressRoute: true, kindMiddleware: true, kindInterceptorRoute: true,
		kindService: true, kindCertificate: false},
	loopruntimev1.OwnershipUnitDomain: {kindIngressRoute: true, kindCertificate: false},
	loopruntimev1.OwnershipUnitCanary: {kindIngressRoute: true, kindAnalysisTemplate: true},
}

type objectKey struct {
	kind schema.GroupKind
	name string
}

// rewriter holds what Rewrite resolves references with.
type rewriter struct {
	units   map[string]SnapshotRoot
	owner   map[objectKey]string // the snapshot root each object hangs from
	place   Placement
	renamed map[objectKey]string
}

// Rewrite returns the objects of a snapshot as the cell applies them under p: each object
// the cell names per root under its instance name (InstanceName), the pods and selectors of
// each workload instance under InstanceLabel, and every reference to such an object
// rewritten to the instance it means. A Service of a workload is reached through the
// instance p.Serving names for that workload.
//
// The list of rewrites is closed. An object of a kind its unit does not hold, a reference to
// an object the snapshot does not hold, or an instance name that is not a DNS label is
// ErrSnapshotInvalid, and nothing of the snapshot is applied.
func Rewrite(s Snapshot, p Placement) ([]SnapshotObject, error) {
	rw := &rewriter{units: map[string]SnapshotRoot{}, owner: map[objectKey]string{}, place: p, renamed: map[objectKey]string{}}
	for _, r := range s.Roots {
		rw.units[r.Name] = r
		if _, ok := p.Roots[r.Name]; !ok {
			return nil, fmt.Errorf("%w: root %s has no root of the record to run under", ErrSnapshotInvalid, r.Name)
		}
	}
	for _, o := range s.Objects {
		u := unstructured.Unstructured{Object: o.Manifest}
		key := objectKey{u.GroupVersionKind().GroupKind(), u.GetName()}
		unit := rw.units[o.Root].Unit
		perRoot, held := instanceKinds[unit][key.kind]
		switch {
		case unit == loopruntimev1.OwnershipUnitComponent:
		case !held:
			return nil, invalid("%s %s: a %s root holds no %s", key.kind.Kind, key.name, unit, key.kind.Kind)
		case perRoot:
			rw.renamed[key] = InstanceName(key.name, p.Roots[o.Root])
		}
		rw.owner[key] = o.Root
	}
	// A ScaledObject the cell names per root takes the canonical name of its Deployment's
	// instance. One of a component root keeps its name, as its Deployment does.
	for key, root := range rw.owner {
		if _, perRoot := rw.renamed[key]; key.kind != kindScaledObject || !perRoot {
			continue
		}
		target, err := rw.scaleTarget(s, key, root)
		if err != nil {
			return nil, err
		}
		rw.renamed[key] = scalebounds.ScaledObjectName(target)
	}
	// An ExternalSecret the cell names per root, and the Secret it writes, take the name of its
	// Deployment's instance with the version after it.
	for key, root := range rw.owner {
		if _, perRoot := rw.renamed[key]; key.kind != kindExternalSecret || !perRoot {
			continue
		}
		name, err := rw.pinnedSecret(key, root)
		if err != nil {
			return nil, err
		}
		rw.renamed[key] = name
	}
	out := make([]SnapshotObject, 0, len(s.Objects))
	for _, o := range s.Objects {
		m, err := rw.object(o)
		if err != nil {
			return nil, err
		}
		out = append(out, SnapshotObject{Root: o.Root, Manifest: m})
	}
	return out, nil
}

// scaleTarget is the instance name of the Deployment a ScaledObject scales: the one of its own
// workload, which the snapshot names in spec.scaleTargetRef.
func (rw *rewriter) scaleTarget(s Snapshot, key objectKey, root string) (string, error) {
	for _, o := range s.Objects {
		u := unstructured.Unstructured{Object: o.Manifest}
		if u.GroupVersionKind().GroupKind() != key.kind || u.GetName() != key.name {
			continue
		}
		name, _, _ := unstructured.NestedString(o.Manifest, "spec", "scaleTargetRef", "name")
		target := objectKey{kindDeployment, name}
		if rw.owner[target] != root {
			return "", invalid("ScaledObject %s scales Deployment %q, not one of its workload", key.name, name)
		}
		return rw.renamed[target], nil
	}
	return "", invalid("ScaledObject %s is not in the snapshot", key.name)
}

// pinnedSecret is the instance name of an ExternalSecret of a workload: the one of the
// Deployment of its own root whose name it starts with, followed by the version.
func (rw *rewriter) pinnedSecret(key objectKey, root string) (string, error) {
	for other, owner := range rw.owner {
		if other.kind != kindDeployment || owner != root || !strings.HasPrefix(key.name, other.name+pinnedSecretInfix) {
			continue
		}
		return rw.renamed[other] + strings.TrimPrefix(key.name, other.name), nil
	}
	return "", invalid("ExternalSecret %s is not named after a Deployment of its workload", key.name)
}

// maxName is the longest name the API server takes for an object of kind: an ExternalSecret's,
// like the Secret it writes, is a DNS subdomain; every other object the cell names per root
// is held to a DNS label.
func maxName(kind schema.GroupKind) int {
	if kind == kindExternalSecret {
		return validation.DNS1123SubdomainMaxLength
	}
	return validation.DNS1123LabelMaxLength
}

func (rw *rewriter) object(o SnapshotObject) (map[string]any, error) {
	m := deepCopy(o.Manifest)
	u := unstructured.Unstructured{Object: m}
	key := objectKey{u.GroupVersionKind().GroupKind(), u.GetName()}
	if name, ok := rw.renamed[key]; ok {
		if limit := maxName(key.kind); len(name) > limit {
			return nil, invalid("%s %s: the instance name %s is longer than %d characters", key.kind.Kind, key.name, name, limit)
		}
		u.SetName(name)
	}
	if rw.units[o.Root].Unit == loopruntimev1.OwnershipUnitComponent {
		return m, nil
	}
	instance := InstanceID(rw.place.Roots[o.Root])
	var err error
	switch key.kind {
	case kindDeployment:
		err = firstOf(
			label(m, instance, "spec", "selector", "matchLabels"),
			label(m, instance, "spec", "template", "metadata", "labels"),
			rw.secretMounts(m, key.name, o.Root))
	case kindPDB:
		err = label(m, instance, "spec", "selector", "matchLabels")
	case kindService:
		if rw.units[o.Root].Unit == loopruntimev1.OwnershipUnitWorkload {
			err = label(m, instance, "spec", "selector")
		}
	case kindScaledObject:
		err = rw.scaledObject(m, key.name, o.Root)
	case kindExternalSecret:
		err = rw.externalSecret(m, key.name)
	case kindInterceptorRoute:
		err = rw.reference(m, func(name string) (string, error) { return rw.service(name) }, "spec", "target", "service")
	case kindIngressRoute:
		err = rw.ingressRoute(m, key.name)
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

func (rw *rewriter) scaledObject(m map[string]any, name, root string) error {
	target, _, _ := unstructured.NestedString(m, "spec", "scaleTargetRef", "name")
	if err := unstructured.SetNestedField(m, rw.renamed[objectKey{kindDeployment, target}], "spec", "scaleTargetRef", "name"); err != nil {
		return invalid("ScaledObject %s: %v", name, err)
	}
	triggers, ok, _ := unstructured.NestedSlice(m, "spec", "triggers")
	if !ok {
		return nil
	}
	for i, t := range triggers {
		trigger, _ := t.(map[string]any)
		route, set, _ := unstructured.NestedString(trigger, "metadata", "interceptorRoute")
		if !set {
			continue
		}
		renamed, held := rw.renamed[objectKey{kindInterceptorRoute, route}]
		if !held {
			return invalid("ScaledObject %s: trigger %d names InterceptorRoute %q, which the snapshot does not hold", name, i, route)
		}
		if err := unstructured.SetNestedField(trigger, renamed, "metadata", "interceptorRoute"); err != nil {
			return invalid("ScaledObject %s: %v", name, err)
		}
		triggers[i] = trigger
	}
	return unstructured.SetNestedSlice(m, triggers, "spec", "triggers")
}

// externalSecret writes the Secret under the ExternalSecret's instance name: the renderer
// names the Secret as the ExternalSecret, and the Deployment mounts it by that name.
func (rw *rewriter) externalSecret(m map[string]any, name string) error {
	target, _, _ := unstructured.NestedString(m, "spec", "target", "name")
	if target != name {
		return invalid("ExternalSecret %s writes Secret %q, not one of its own name", name, target)
	}
	return unstructured.SetNestedField(m, rw.renamed[objectKey{kindExternalSecret, name}], "spec", "target", "name")
}

// secretMounts leads each envFrom of the Deployment's containers that mounts the Secret of an
// ExternalSecret of the snapshot to that Secret's instance name. A Secret the snapshot does not
// write, such as the secret sync's, keeps its name; one of another root's ExternalSecret is
// refused, as the pods of one instance never read another's values.
func (rw *rewriter) secretMounts(m map[string]any, name, root string) error {
	for _, field := range []string{"initContainers", "containers"} {
		containers, _, _ := unstructured.NestedSlice(m, "spec", "template", "spec", field)
		for i, c := range containers {
			container, _ := c.(map[string]any)
			sources, _, _ := unstructured.NestedSlice(container, "envFrom")
			for j, src := range sources {
				source, _ := src.(map[string]any)
				secret, set, _ := unstructured.NestedString(source, "secretRef", "name")
				key := objectKey{kindExternalSecret, secret}
				owner, held := rw.owner[key]
				if !set || !held {
					continue
				}
				if owner != root {
					return invalid("Deployment %s mounts Secret %s of another workload", name, secret)
				}
				if err := unstructured.SetNestedField(source, rw.renamed[key], "secretRef", "name"); err != nil {
					return invalid("Deployment %s: %v", name, err)
				}
				sources[j] = source
			}
			if len(sources) == 0 {
				continue
			}
			if err := unstructured.SetNestedSlice(container, sources, "envFrom"); err != nil {
				return invalid("Deployment %s: %v", name, err)
			}
			containers[i] = container
		}
		if len(containers) == 0 {
			continue
		}
		if err := unstructured.SetNestedSlice(m, containers, "spec", "template", "spec", field); err != nil {
			return invalid("Deployment %s: %v", name, err)
		}
	}
	return nil
}

func (rw *rewriter) ingressRoute(m map[string]any, name string) error {
	routes, _, _ := unstructured.NestedSlice(m, "spec", "routes")
	for i, r := range routes {
		route, _ := r.(map[string]any)
		services, _, _ := unstructured.NestedSlice(route, "services")
		for j, s := range services {
			svc, _ := s.(map[string]any)
			target, _, _ := unstructured.NestedString(svc, "name")
			kind, _, _ := unstructured.NestedString(svc, "kind")
			var renamed string
			var err error
			switch kind {
			case "", "Service":
				renamed, err = rw.service(target)
			case "TraefikService":
				renamed, err = rw.traefikService(target)
			default:
				err = invalid("route %d leads to a %s, which the cell does not name", i, kind)
			}
			if err != nil {
				return invalid("IngressRoute %s: %v", name, err)
			}
			svc["name"] = renamed
			services[j] = svc
		}
		if len(services) > 0 {
			route["services"] = services
		}
		middlewares, _, _ := unstructured.NestedSlice(route, "middlewares")
		for j, mw := range middlewares {
			ref, _ := mw.(map[string]any)
			target, _, _ := unstructured.NestedString(ref, "name")
			renamed, held := rw.renamed[objectKey{kindMiddleware, target}]
			if !held {
				return invalid("IngressRoute %s: route %d uses Middleware %q, which the snapshot does not hold", name, i, target)
			}
			ref["name"] = renamed
			middlewares[j] = ref
		}
		if len(middlewares) > 0 {
			route["middlewares"] = middlewares
		}
		routes[i] = route
	}
	if len(routes) == 0 {
		return nil
	}
	return unstructured.SetNestedSlice(m, routes, "spec", "routes")
}

// service is the name a route reaches the Service of base name by: a workload's Service
// through the serving instance of the workload, any other through its own root's name.
func (rw *rewriter) service(base string) (string, error) {
	key := objectKey{kindService, base}
	root, held := rw.owner[key]
	if !held {
		return "", invalid("Service %q is not in the snapshot", base)
	}
	if rw.units[root].Unit != loopruntimev1.OwnershipUnitWorkload {
		return rw.renamed[key], nil
	}
	serving, ok := rw.place.Serving[root]
	if !ok {
		return "", invalid("workload %s has no serving instance", root)
	}
	return InstanceName(base, serving), nil
}

// traefikService is the name of a canary's weighted TraefikService, which bears its canary
// root's name and which the canary writes per root.
func (rw *rewriter) traefikService(base string) (string, error) {
	r, ok := rw.units[base]
	if !ok || r.Unit != loopruntimev1.OwnershipUnitCanary {
		return "", invalid("TraefikService %q is not the one of a canary root", base)
	}
	return InstanceName(base, rw.place.Roots[base]), nil
}

func (rw *rewriter) reference(m map[string]any, resolve func(string) (string, error), path ...string) error {
	name, ok, _ := unstructured.NestedString(m, path...)
	if !ok {
		return nil
	}
	renamed, err := resolve(name)
	if err != nil {
		return err
	}
	return unstructured.SetNestedField(m, renamed, path...)
}

// label sets InstanceLabel on the string map at path, which the object must hold.
func label(m map[string]any, instance string, path ...string) error {
	labels, ok, err := unstructured.NestedStringMap(m, path...)
	if err != nil || !ok || len(labels) == 0 {
		return invalid("%v holds no labels to mark the instance with", path)
	}
	labels[InstanceLabel] = instance
	return unstructured.SetNestedStringMap(m, labels, path...)
}

func firstOf(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func deepCopy(m map[string]any) map[string]any {
	return (&unstructured.Unstructured{Object: m}).DeepCopy().Object
}
