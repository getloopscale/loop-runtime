// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"

	sigsyaml "sigs.k8s.io/yaml"
)

// The snapshot of a delivery revision, version 1: the content the outbox records for a
// revision and the cell's delivery agent writes into the environment's EnvironmentRelease
// (#1397). The cell reads it with operators/internal/celldelivery.ParseSnapshot, which refuses
// any byte that is not this encoding; the fixtures of testdata/cell-snapshot are what both
// sides test against.
//
// A snapshot holds the revision's ownership roots and the objects that hang from each. Each
// app of the render is one component with its units:
//
//	component  <project>-<app>            no objects; lives as long as the app
//	workload   <project>-<app>-workload   what the pods run, and the objects that scale them
//	routes     <project>-<app>-routes     the app's Service and its default route (servers only)
//	domain     the custom domain's route  one per custom domain of the app
//
// A domain refers to the routes, the routes to the workload and the workload to the
// component. A root's content is the digest of what the unit runs: the cell reuses a root
// whose name and content a later revision repeats.

// SnapshotSchemaVersion is the version of the snapshot this renderer produces.
const SnapshotSchemaVersion = 1

// MaxSnapshotBytes bounds a snapshot. The cell refuses a larger one (celldelivery's
// MaxSnapshotBytes holds the same number), and its API server would refuse the release
// that carries it in base64, which the agent takes as a definitive failure; the API refuses
// it first.
const MaxSnapshotBytes = 512 << 10

// MaxSnapshotComponents is the most component roots a snapshot holds: a status carries at
// most 64 components (operators/api/v1 ComponentStatus, the outbox's delivery_report_status),
// and a revision certifies only when one status reports every component of it.
const MaxSnapshotComponents = 64

// The units a snapshot root may be: OwnershipUnit of operators/api/v1.
const (
	snapshotUnitComponent = "component"
	snapshotUnitWorkload  = "workload"
	snapshotUnitRoutes    = "routes"
	snapshotUnitDomain    = "domain"
)

// customDomainAnnotation marks the objects the renderer makes for a custom domain.
const customDomainAnnotation = "runtime.getloopscale.com/custom-domain"

var (
	// ErrSnapshotUnsupported is a render the snapshot cannot carry: a canary renders an Argo
	// Rollout, which the cell does not deliver.
	ErrSnapshotUnsupported = errors.New("the render cannot be delivered as a snapshot")
	// ErrSnapshotInvalid is a render whose snapshot would break the format: a root name that
	// is not a DNS label, an object of a kind no unit holds, a number that is not an integer.
	ErrSnapshotInvalid = errors.New("the render does not make a valid snapshot")
	// ErrSnapshotTooLarge is a snapshot above MaxSnapshotBytes.
	ErrSnapshotTooLarge = errors.New("the snapshot is larger than a cell takes")
)

// snapshotUnitOfKind is the unit each kind of object hangs from, for the objects that are
// not a custom domain's. A kind not listed is refused: every kind the renderer emits for a
// direct or worker delivery is here.
var snapshotUnitOfKind = map[string]string{
	"Deployment":          snapshotUnitWorkload,
	"PodDisruptionBudget": snapshotUnitWorkload,
	"ScaledObject":        snapshotUnitWorkload,
	"Service":             snapshotUnitRoutes,
	"Certificate":         snapshotUnitRoutes,
	"Middleware":          snapshotUnitRoutes,
	"IngressRoute":        snapshotUnitRoutes,
	"InterceptorRoute":    snapshotUnitRoutes,
}

// workloadDigestExcludes are the fields of the workload's Deployment left out of its
// digest, the workloadDigest. Everything else of the Deployment is in: its metadata, its
// selector, strategy and deadlines, and its whole pod template (image by digest, command,
// env and envFrom, resources, volumes, probes, security context, priority, the build stamp).
// Left out:
//   - spec.replicas, the scale's, which a revision of scale alone changes in place;
//   - the release-id annotation, which names the release row and not what the pods run: a
//     build's first render has none, and a later render of the same build for scale or a
//     domain names its release.
//
// The other objects of the workload (its PodDisruptionBudget and ScaledObject) are not in
// the digest: they are applied to the instance that runs, whatever their values.
var workloadDigestExcludes = [][]string{
	{"spec", "replicas"},
	{"metadata", "annotations", "runtime.getloopscale.com/release-id"},
}

var snapshotRootName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

type snapshot struct {
	SchemaVersion int              `json:"schemaVersion"`
	Roots         []snapshotRoot   `json:"roots"`
	Objects       []snapshotObject `json:"objects"`
}

type snapshotRoot struct {
	Name     string   `json:"name"`
	Unit     string   `json:"unit"`
	Content  string   `json:"content"`
	RefersTo []string `json:"refersTo"`
}

type snapshotObject struct {
	Root     string         `json:"root"`
	Manifest map[string]any `json:"manifest"`
}

// componentIdentity is what a component's content digests: the app and its type. A new
// release of the app keeps it; a server that becomes a worker is another component.
type componentIdentity struct {
	App  string `json:"app"`
	Type string `json:"type"`
}

// RenderSnapshot renders the input as the snapshot version 1 of a delivery revision: the
// bytes the outbox records, whose SHA-256 is the revision's snapshot digest. One input gives
// one sequence of bytes, whatever the order of its apps and domains.
func RenderSnapshot(input RenderInput) ([]byte, error) {
	if input.ProgressiveDelivery {
		return nil, fmt.Errorf("%w: progressive delivery renders an Argo Rollout", ErrSnapshotUnsupported)
	}
	if len(input.Apps) == 0 {
		return nil, fmt.Errorf("%w: a render without apps has no units", ErrSnapshotInvalid)
	}
	perApp, shared, err := renderAppDocs(input)
	if err != nil {
		return nil, err
	}
	if len(shared) > 0 {
		host := sharedRoutesHost(input)
		if host < 0 {
			return nil, fmt.Errorf("%w: the environment's shared routing has no app behind the interceptor", ErrSnapshotInvalid)
		}
		perApp[host] = append(slices.Clone(perApp[host]), shared...)
	}
	s := snapshot{SchemaVersion: SnapshotSchemaVersion, Roots: []snapshotRoot{}, Objects: []snapshotObject{}}
	for i, docs := range perApp {
		roots, objects, err := appSnapshot(input.ProjectID, input.Apps[i], docs)
		if err != nil {
			return nil, fmt.Errorf("manifests: app %q: %w", input.Apps[i].Name, err)
		}
		s.Roots = append(s.Roots, roots...)
		s.Objects = append(s.Objects, objects...)
	}
	if components := countComponents(s.Roots); components > MaxSnapshotComponents {
		return nil, fmt.Errorf("%w: %d components, at most %d: one status reports them all", ErrSnapshotInvalid, components, MaxSnapshotComponents)
	}
	slices.SortFunc(s.Roots, func(a, b snapshotRoot) int { return cmp.Compare(a.Name, b.Name) })
	for i := 1; i < len(s.Roots); i++ {
		if s.Roots[i-1].Name == s.Roots[i].Name {
			return nil, fmt.Errorf("%w: two units are named %s", ErrSnapshotInvalid, s.Roots[i].Name)
		}
	}
	slices.SortFunc(s.Objects, compareSnapshotObjects)
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("manifests: encode the snapshot: %w", err)
	}
	if len(raw) > MaxSnapshotBytes {
		return nil, fmt.Errorf("%w: %d bytes, at most %d", ErrSnapshotTooLarge, len(raw), MaxSnapshotBytes)
	}
	return raw, nil
}

// sharedRoutesHost is the index of the app whose routes unit holds the documents the
// environment's apps share: the interceptor's Service, which every app behind the interceptor
// routes through. Of those apps it is the one with the smallest name, so the order of the
// apps does not move the Service. -1 when no app is behind the interceptor.
func sharedRoutesHost(input RenderInput) int {
	host := -1
	for i, app := range input.Apps {
		if receivesInterceptorRoute(app) && (host < 0 || app.Name < input.Apps[host].Name) {
			host = i
		}
	}
	return host
}

// appSnapshot is the roots of one app and its objects, each under its unit.
func appSnapshot(projectID string, app AppManifestInput, docs []K8sDoc) ([]snapshotRoot, []snapshotObject, error) {
	component := resourceName(projectID, app.Name)
	workload, routes := component+"-workload", component+"-routes"
	appType := ServiceTypeServer
	if app.Type == ServiceTypeWorker {
		appType = ServiceTypeWorker
	}
	domains := map[string][]map[string]any{}
	var workloadObjects, routeObjects []map[string]any
	var objects []snapshotObject
	for _, doc := range docs {
		m, err := snapshotManifest(doc)
		if err != nil {
			return nil, nil, err
		}
		root := ""
		if domain, ok := customDomainOf(m); ok {
			root, _ = domainResourceNames(domain)
			domains[root] = append(domains[root], m)
		} else {
			switch snapshotUnitOfKind[doc.Kind] {
			case snapshotUnitWorkload:
				root = workload
				workloadObjects = append(workloadObjects, m)
			case snapshotUnitRoutes:
				root = routes
				routeObjects = append(routeObjects, m)
			default:
				return nil, nil, fmt.Errorf("%w: no unit holds a %s (%s)", ErrSnapshotInvalid, doc.Kind, doc.Name)
			}
		}
		objects = append(objects, snapshotObject{Root: root, Manifest: m})
	}

	componentContent, err := digestJSON(componentIdentity{App: app.Name, Type: appType})
	if err != nil {
		return nil, nil, err
	}
	workloadContent, err := workloadDigest(workloadObjects)
	if err != nil {
		return nil, nil, err
	}
	roots := []snapshotRoot{
		{Name: component, Unit: snapshotUnitComponent, Content: componentContent, RefersTo: []string{}},
		{Name: workload, Unit: snapshotUnitWorkload, Content: workloadContent, RefersTo: []string{component}},
	}
	if len(routeObjects) > 0 {
		content, err := objectsDigest(routeObjects)
		if err != nil {
			return nil, nil, err
		}
		roots = append(roots, snapshotRoot{Name: routes, Unit: snapshotUnitRoutes, Content: content, RefersTo: []string{workload}})
	}
	for name, ms := range domains {
		content, err := objectsDigest(ms)
		if err != nil {
			return nil, nil, err
		}
		roots = append(roots, snapshotRoot{Name: name, Unit: snapshotUnitDomain, Content: content, RefersTo: []string{routes}})
	}
	for _, r := range roots {
		if len(r.Name) > 63 || !snapshotRootName.MatchString(r.Name) {
			return nil, nil, fmt.Errorf("%w: unit name %q is not a DNS label of at most 63 characters", ErrSnapshotInvalid, r.Name)
		}
	}
	return roots, objects, nil
}

// snapshotManifest is a rendered document as the snapshot holds it: its JSON, numbers kept
// as written. Every number must be an integer in its shortest form, the only numbers the
// cell reads.
func snapshotManifest(doc K8sDoc) (map[string]any, error) {
	raw, err := sigsyaml.YAMLToJSON([]byte(doc.YAML))
	if err != nil {
		return nil, fmt.Errorf("manifests: %s %s to JSON: %w", doc.Kind, doc.Name, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("manifests: decode %s %s: %w", doc.Kind, doc.Name, err)
	}
	if n, ok := nonIntegerNumber(m); ok {
		return nil, fmt.Errorf("%w: %s %s holds the number %s", ErrSnapshotInvalid, doc.Kind, doc.Name, n)
	}
	return m, nil
}

func nonIntegerNumber(v any) (string, bool) {
	switch v := v.(type) {
	case json.Number:
		i, err := strconv.ParseInt(string(v), 10, 64)
		if err != nil || strconv.FormatInt(i, 10) != string(v) {
			return string(v), true
		}
	case map[string]any:
		for _, e := range v {
			if n, ok := nonIntegerNumber(e); ok {
				return n, true
			}
		}
	case []any:
		for _, e := range v {
			if n, ok := nonIntegerNumber(e); ok {
				return n, true
			}
		}
	}
	return "", false
}

func customDomainOf(m map[string]any) (string, bool) {
	meta, _ := m["metadata"].(map[string]any)
	annotations, _ := meta["annotations"].(map[string]any)
	domain, ok := annotations[customDomainAnnotation].(string)
	return domain, ok && domain != ""
}

// workloadDigest is the content of a workload: the digest of its one Deployment without the
// fields of workloadDigestExcludes.
func workloadDigest(objects []map[string]any) (string, error) {
	var deployment map[string]any
	for _, m := range objects {
		if m["kind"] == "Deployment" {
			if deployment != nil {
				return "", fmt.Errorf("%w: a workload with two Deployments", ErrSnapshotInvalid)
			}
			deployment = m
		}
	}
	if deployment == nil {
		return "", fmt.Errorf("%w: a workload without a Deployment", ErrSnapshotInvalid)
	}
	pruned := deepCopyJSON(deployment).(map[string]any)
	for _, path := range workloadDigestExcludes {
		parent := pruned
		for _, key := range path[:len(path)-1] {
			parent, _ = parent[key].(map[string]any)
		}
		if parent != nil {
			delete(parent, path[len(path)-1])
		}
	}
	return digestJSON(pruned)
}

// objectsDigest is the content of a unit that runs its objects as they are: the digest of
// the objects in the order the snapshot holds them.
func objectsDigest(objects []map[string]any) (string, error) {
	sorted := slices.Clone(objects)
	slices.SortFunc(sorted, func(a, b map[string]any) int {
		return compareSnapshotObjects(snapshotObject{Manifest: a}, snapshotObject{Manifest: b})
	})
	return digestJSON(sorted)
}

func digestJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("manifests: encode a unit's content: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func deepCopyJSON(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = deepCopyJSON(e)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = deepCopyJSON(e)
		}
		return out
	}
	return v
}

// compareSnapshotObjects is the order of a snapshot's objects: root, apiVersion, kind and
// name, as the cell checks it.
func compareSnapshotObjects(a, b snapshotObject) int {
	str := func(m map[string]any, key string) string { s, _ := m[key].(string); return s }
	name := func(m map[string]any) string { meta, _ := m["metadata"].(map[string]any); return str(meta, "name") }
	return cmp.Or(cmp.Compare(a.Root, b.Root), cmp.Compare(str(a.Manifest, "apiVersion"), str(b.Manifest, "apiVersion")),
		cmp.Compare(str(a.Manifest, "kind"), str(b.Manifest, "kind")), cmp.Compare(name(a.Manifest), name(b.Manifest)))
}

func countComponents(roots []snapshotRoot) int {
	n := 0
	for _, r := range roots {
		if r.Unit == snapshotUnitComponent {
			n++
		}
	}
	return n
}
