// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// PreviewEntryPoint is the routers' private entry point, on each router pod's loopback, where
// the cell proves a candidate server's route before the promotion (#1967).
const PreviewEntryPoint = cellapi.PreviewEntryPoint

// InstanceHeader is the request header a preview twin matches, naming the instance it leads to.
const InstanceHeader = cellapi.InstanceHeader

// IsPreview says whether a route's entry points are exactly the preview entry point: the twin
// the cell derives for a candidate, which the stable routes' readers leave out.
func IsPreview(entryPoints []string) bool {
	return len(entryPoints) == 1 && entryPoints[0] == PreviewEntryPoint
}

// previewInfix joins a stable route's name and the instance ID in its twin's name.
const previewInfix = "-p-"

// PreviewRouteName is the name of the twin of stable route stable for the instance whose ID is
// instanceID: <stable>-p-<instanceID>, a DNS label. A stable name too long for that is cut, and
// eight hex digits of its hash keep two long names that share a prefix apart.
func PreviewRouteName(stable, instanceID string) string {
	name := stable + previewInfix + instanceID
	if len(name) <= validation.DNS1123LabelMaxLength {
		return name
	}
	sum := sha256.Sum256([]byte(stable))
	suffix := "-" + hex.EncodeToString(sum[:4]) + previewInfix + instanceID
	return stable[:validation.DNS1123LabelMaxLength-len(suffix)] + suffix
}

// PreviewOptions are the routers' settings a twin names.
type PreviewOptions struct {
	// RouterNamespace is the namespace of the router release, where the TLSOption is.
	RouterNamespace string
	// TLSOption is the TLSOption the twin's TLS names: one without client authentication,
	// since the prober sends no client certificate.
	TLSOption string
}

// PreviewTwins returns the twins the cell writes for the candidates of s under p: for each
// direct server whose instance is not the one serving yet (p.Serving differs from p.Roots), a
// twin of each IngressRoute of its routes and domain units. A twin leads to the candidate's own
// instance, on PreviewEntryPoint alone, and each of its routes matches the stable route's host
// and InstanceHeader with the instance's ID, so the twins of two instances of one host never
// compete. Its TLS names opts.TLSOption. It hangs from the workload's root, so it goes with the
// candidate's instance.
//
// A server that scales to zero, a progressive one, a worker, and a workload whose instance
// already serves (the first deploy, or a revision that shares its root with the confirmed one)
// get no twin. A stable route that is not on the public entry points, or whose match is not
// exactly Host(`<host>`), is ErrSnapshotInvalid.
func PreviewTwins(s Snapshot, p Placement, opts PreviewOptions) ([]SnapshotObject, error) {
	if opts.RouterNamespace == "" || opts.TLSOption == "" {
		return nil, fmt.Errorf("celldelivery: a preview twin needs the router namespace and its TLSOption, not %+v", opts)
	}
	byName := map[string]SnapshotRoot{}
	for _, r := range s.Roots {
		byName[r.Name] = r
	}
	// The workload each routes and domain root leads to.
	leadsTo := map[string]string{}
	for _, r := range s.Roots {
		if r.Unit == loopruntimev1.OwnershipUnitRoutes && len(r.RefersTo) == 1 {
			leadsTo[r.Name] = r.RefersTo[0]
		}
	}
	for _, r := range s.Roots {
		if r.Unit == loopruntimev1.OwnershipUnitDomain && len(r.RefersTo) == 1 {
			if w, ok := leadsTo[r.RefersTo[0]]; ok {
				leadsTo[r.Name] = w
			}
		}
	}
	var out []SnapshotObject
	for _, w := range s.Roots {
		if !previewed(w, p) {
			continue
		}
		// The routes rewritten to the candidate's own instance, as they will lead there once
		// it is confirmed.
		own := Placement{Roots: p.Roots, Serving: with(p.Serving, w.Name, p.Roots[w.Name]), Revisions: p.Revisions, Unrevisioned: p.Unrevisioned}
		objects, err := Rewrite(s, own)
		if err != nil {
			return nil, err
		}
		id := InstanceID(p.Roots[w.Name])
		for _, o := range objects {
			u := unstructured.Unstructured{Object: o.Manifest}
			if leadsTo[o.Root] != w.Name || u.GroupVersionKind().GroupKind() != kindIngressRoute {
				continue
			}
			twin, err := previewTwin(u, id, opts)
			if err != nil {
				return nil, err
			}
			out = append(out, SnapshotObject{Root: w.Name, Manifest: twin})
		}
	}
	return out, nil
}

// previewed says whether workload w gets twins under p: a direct server with a floor whose
// instance is not the serving one.
func previewed(w SnapshotRoot, p Placement) bool {
	if w.Unit != loopruntimev1.OwnershipUnitWorkload || w.Role != RoleServer || w.Delivery != DeliveryDirect {
		return false
	}
	if w.MinReplicas == nil || *w.MinReplicas < 1 {
		return false
	}
	return p.Serving[w.Name] != p.Roots[w.Name]
}

// with is m with key set to value, m unchanged.
func with(m map[string]string, key, value string) map[string]string {
	out := make(map[string]string, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	out[key] = value
	return out
}

// previewTwin is the twin of the stable route u for the instance whose ID is id.
func previewTwin(u unstructured.Unstructured, id string, opts PreviewOptions) (map[string]any, error) {
	name := u.GetName()
	eps, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "entryPoints")
	if len(eps) == 0 || slices.ContainsFunc(eps, func(ep string) bool { return !cellapi.IsIngressEntryPoint(ep) }) {
		return nil, invalid("IngressRoute %s: a stable route is on the public entry points, not %v", name, eps)
	}
	twin := runtime.DeepCopyJSON(u.Object)
	routes, _, _ := unstructured.NestedSlice(twin, "spec", "routes")
	if len(routes) == 0 {
		return nil, invalid("IngressRoute %s has no route to twin", name)
	}
	for i, r := range routes {
		route, ok := r.(map[string]any)
		match, _ := route["match"].(string)
		host, isHost := hostOf(match)
		if !ok || !isHost {
			return nil, invalid("IngressRoute %s: route %d matches %q, not exactly Host(`<host>`)", name, i, match)
		}
		route["match"] = "Host(`" + host + "`) && Header(`" + InstanceHeader + "`, `" + id + "`)"
	}
	if err := unstructured.SetNestedSlice(twin, routes, "spec", "routes"); err != nil {
		return nil, err
	}
	if err := unstructured.SetNestedStringSlice(twin, []string{PreviewEntryPoint}, "spec", "entryPoints"); err != nil {
		return nil, err
	}
	if err := unstructured.SetNestedMap(twin, map[string]any{"name": opts.TLSOption, "namespace": opts.RouterNamespace}, "spec", "tls", "options"); err != nil {
		return nil, err
	}
	if err := unstructured.SetNestedField(twin, PreviewRouteName(name, id), "metadata", "name"); err != nil {
		return nil, err
	}
	return twin, nil
}

// hostOf is the host of a match that is exactly Host(`<host>`).
func hostOf(match string) (string, bool) {
	const prefix, suffix = "Host(`", "`)"
	if len(match) <= len(prefix)+len(suffix) || match[:len(prefix)] != prefix || match[len(match)-len(suffix):] != suffix {
		return "", false
	}
	host := match[len(prefix) : len(match)-len(suffix)]
	for _, c := range host {
		if c == '`' || c == '(' || c == ')' || c == ' ' || c == '&' || c == '|' {
			return "", false
		}
	}
	return host, true
}
