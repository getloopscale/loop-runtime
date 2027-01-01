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
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	sigsyaml "sigs.k8s.io/yaml"

	"github.com/getloopscale/loop-runtime/pkg/cellapi"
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
//	workload   <project>-<app>-workload   what the pods run, the app's Service, and the objects
//	                                      that scale them
//	routes     <project>-<app>-routes     the app's default route (servers only)
//	domain     the custom domain's route  one per custom domain of the app
//	canary     <project>-<app>-canary     the weighted routes and the analysis of a canary
//
// A domain refers to the routes, the routes to the workload and the workload to the
// component; a canary refers to the routes and the domains of its app. A root's content is
// the digest of what the unit runs: the cell reuses a root whose name and content a later
// revision repeats.
//
// The objects carry base names: the Deployment and the Service are <project>-<app>, and the
// routes name that Service. The cell gives each workload instance names of its own and
// rewrites those references to the instance that serves (#1505), so a candidate is prepared
// beside the confirmed instance.
//
// A canary is the cell's (#1302): two Deployments, the confirmed and the candidate, each with
// its Service, and a TraefikService that weighs the two, which the operator alone writes and
// the snapshot does not hold. A stable route of priority 10 goes straight to the confirmed
// Service, so the served path never depends on the weighted object; the canary unit's
// weighted route, the stable one with priority 20 and the TraefikService as its backend, wins
// while it is served. In a progressive environment every server with a positive floor is
// delivered by canary; a server that scales to zero and a worker are delivered directly, and
// their workload says why (§6.8 of the plan). Every direct workload says why, so the cell
// never guesses whether its environment runs canaries.

// SnapshotSchemaVersion is the version of the snapshot this renderer produces.
const SnapshotSchemaVersion = 1

// MaxSnapshotBytes bounds a snapshot as it travels to the cell, in gzip
// (cellapi.MaxSnapshotBytes). The cell refuses a larger one, and its API server would refuse
// the release that carries it in base64, which the agent takes as a definitive failure; the
// API refuses it first. The outbox keeps the canonical bytes; the cell gateway encodes them.
const MaxSnapshotBytes = cellapi.MaxSnapshotBytes

// MaxDecodedSnapshotBytes bounds a snapshot's canonical bytes, what a cell holds once it
// decodes them (cellapi.MaxDecodedSnapshotBytes).
const MaxDecodedSnapshotBytes = cellapi.MaxDecodedSnapshotBytes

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
	snapshotUnitCanary    = "canary"
)

// The delivery of a workload: the operator runs a canary for a progressive one only.
const (
	snapshotDeliveryDirect      = "direct"
	snapshotDeliveryProgressive = "progressive"
	// The reasons a workload is delivered directly: its environment runs no canary, or, in
	// one that does, the workload scales to zero, is a worker, or its cell runs no canary.
	snapshotDirectEnvironment = "environment"
	snapshotDirectScaleToZero = "scaleToZero"
	snapshotDirectWorker      = "worker"
	// snapshotDirectCellLevel: the environment runs canaries and the cell's operator does
	// not (RenderInput.CellOperatorLevel).
	snapshotDirectCellLevel = "cellLevel"
	// snapshotDirectPaused: the environment is paused (RenderInput.Paused). A canary would
	// weigh two instances held at zero, and its weighted route would lead around the paused
	// Service.
	snapshotDirectPaused = cellapi.DirectReasonPaused
)

// CanaryOperatorLevel is the operator level a canary unit requires (SnapshotOperatorLevel).
const CanaryOperatorLevel = 2

// The priorities of an app's routes. The weighted route of a canary wins over the stable one
// of the same rule while Traefik serves it, and the stable route serves when it does not.
const (
	stableRoutePriority   = 10
	weightedRoutePriority = 20
)

// canaryAnalysisArg is the argument of a canary's AnalysisTemplate that names the candidate
// it measures: the Traefik service of the candidate's Service, <namespace>-<service>-<port>
// @kubernetescrd. The operator fills it when it creates the AnalysisRun of a step, because
// only the cell knows the candidate instance's Service.
const canaryAnalysisArg = "traefik-service"

// customDomainAnnotation marks the objects the renderer makes for a custom domain.
const customDomainAnnotation = "runtime.getloopscale.com/custom-domain"

var (
	// ErrSnapshotInvalid is a render whose snapshot would break the format: a root name that
	// is not a DNS label, an object of a kind no unit holds, a number that is not an integer.
	ErrSnapshotInvalid = errors.New("the render does not make a valid snapshot")
	// ErrSnapshotTooLarge is a snapshot above MaxDecodedSnapshotBytes, or one whose gzip is
	// above MaxSnapshotBytes.
	ErrSnapshotTooLarge = errors.New("the snapshot is larger than a cell takes")
)

// snapshotUnitOfKind is the unit each kind of object hangs from, for the objects that are
// not a custom domain's. A kind not listed is refused: every kind the renderer emits for a
// direct or worker delivery is here.
var snapshotUnitOfKind = map[string]string{
	"Deployment":          snapshotUnitWorkload,
	"PodDisruptionBudget": snapshotUnitWorkload,
	"ScaledObject":        snapshotUnitWorkload,
	"Service":             snapshotUnitWorkload,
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
// The other objects of the workload (its Service, PodDisruptionBudget and ScaledObject) are
// not in the digest: they are applied to the instance that runs, whatever their values.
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

// snapshotRoot is one unit. The fields after refersTo belong to one unit each, and the
// encoding leaves them out elsewhere: the order of the fields is the order the cell's
// celldelivery.SnapshotRoot declares, which its canonical encoding follows.
type snapshotRoot struct {
	Name     string   `json:"name"`
	Unit     string   `json:"unit"`
	Content  string   `json:"content"`
	RefersTo []string `json:"refersTo"`
	// Role is a workload's: server or worker.
	Role string `json:"role,omitempty"`
	// MinReplicas is a workload's floor, the fewest replicas the scale admission lets it
	// run: its ScaledObject's minimum when it has one, its replicas otherwise.
	MinReplicas *int64 `json:"minReplicas,omitempty"`
	// Delivery is a workload's: direct or progressive.
	Delivery string `json:"delivery,omitempty"`
	// DirectReason is why a workload is delivered directly: environment, scaleToZero or
	// worker.
	DirectReason string `json:"directReason,omitempty"`
	// Steps are a canary's: the candidate's weight at each step, from 0 to 100.
	Steps []int64 `json:"steps,omitempty"`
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

// SnapshotOf is the snapshot of the render input Input, rendered when asked: the
// deploycontracts.SnapshotSource a build's result carries to the delivery.
type SnapshotOf struct {
	Input RenderInput
}

// Snapshot renders Input with RenderSnapshot.
func (s SnapshotOf) Snapshot() ([]byte, error) {
	return RenderSnapshot(s.Input)
}

// EmptySnapshot is the snapshot of an environment whose last app was removed: no unit and
// no object. The cell prepares it as a revision that serves nothing, and the core activates
// it only for the removal of the last app (migration delivery_remove_app).
func EmptySnapshot() []byte {
	raw, err := json.Marshal(snapshot{SchemaVersion: SnapshotSchemaVersion, Roots: []snapshotRoot{}, Objects: []snapshotObject{}})
	if err != nil {
		panic(fmt.Sprintf("manifests: encode the empty snapshot: %v", err))
	}
	return raw
}

// RenderSnapshot renders the input as the snapshot version 1 of a delivery revision: the
// bytes the outbox records, whose SHA-256 is the revision's snapshot digest. One input gives
// one sequence of bytes, whatever the order of its apps and domains. An app that scales to
// zero is refused (ScaleToZeroUnavailableOnOperatorCell): every deploy, rollback and change of
// configuration of an operator cell renders here, so none reaches the cell.
func RenderSnapshot(input RenderInput) ([]byte, error) {
	if err := refuseScaleToZero(input); err != nil {
		return nil, err
	}
	return renderSnapshot(input)
}

// renderSnapshot is RenderSnapshot without the refusal of scale to zero: the snapshot an
// operator cell reads once it serves an app at zero (#2027). The fixtures of that shape, which
// the cell's tests read, are rendered here.
func renderSnapshot(input RenderInput) ([]byte, error) {
	if len(input.Apps) == 0 {
		return nil, fmt.Errorf("%w: a render without apps has no units", ErrSnapshotInvalid)
	}
	// The workloads, Services and routes are the direct path's in every environment: the
	// canary is the cell's, not an Argo Rollout. ProgressiveDelivery decides only which
	// servers get a canary unit.
	progressive := input.ProgressiveDelivery
	canaryCell := input.CellOperatorLevel >= CanaryOperatorLevel
	direct := input
	direct.ProgressiveDelivery = false
	// Every workload is scaled by its canonical ScaledObject, so a scale, a pause and a resume
	// change only objects the confirmed revision already has.
	direct.PermanentScaleChain = true
	if err := checkSecretPins(input); err != nil {
		return nil, err
	}
	// The interceptor's and the paused Services are the cell's: it keeps both in every
	// namespace it delivers to, under the exact names its admission admits, which the
	// per-root names of a snapshot's objects would change. The snapshot's routes name them.
	perApp, _, err := renderAppDocs(direct, true)
	if err != nil {
		return nil, err
	}
	scope, err := newRenderScope(direct)
	if err != nil {
		return nil, err
	}
	scope.pinSecrets = true
	s := snapshot{SchemaVersion: SnapshotSchemaVersion, Roots: []snapshotRoot{}, Objects: []snapshotObject{}}
	for i, docs := range perApp {
		roots, objects, err := appSnapshot(scope, progressive, canaryCell, input.Apps[i], docs)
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
	// The render refuses an object named twice; the canary's objects are named after the
	// routes of the app, and could take the name of another app's object.
	held := map[[2]string]bool{}
	for _, o := range s.Objects {
		id := [2]string{objectString(o.Manifest, "apiVersion") + "/" + objectString(o.Manifest, "kind"), objectName(o.Manifest)}
		if held[id] {
			return nil, fmt.Errorf("%w: two objects are %s %s", ErrSnapshotInvalid, id[0], id[1])
		}
		held[id] = true
	}
	if err := checkTraefikBackends(s.Objects); err != nil {
		return nil, err
	}
	if err := checkInstanceNames(s); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("manifests: encode the snapshot: %w", err)
	}
	if len(raw) > MaxDecodedSnapshotBytes {
		return nil, fmt.Errorf("%w: %d canonical bytes, at most %d", ErrSnapshotTooLarge, len(raw), MaxDecodedSnapshotBytes)
	}
	encoded, err := cellapi.EncodeSnapshotGzip(raw)
	if err != nil {
		return nil, fmt.Errorf("manifests: %w", err)
	}
	if len(encoded) > MaxSnapshotBytes {
		return nil, fmt.Errorf("%w: %d bytes as they travel in gzip, at most %d", ErrSnapshotTooLarge, len(encoded), MaxSnapshotBytes)
	}
	return raw, nil
}

// checkTraefikBackends refuses two TraefikService backends of the routes that Traefik takes for
// one. Traefik's Kubernetes CRD provider names a TraefikService by its namespace and name joined
// and normalized: every run of characters that are not letters or digits becomes one '-'
// (provider.Normalize of Traefik v3.8.2, without safeNaming, which the cell's chart leaves off).
// shop-cart-v2-canary and shop-cart--v2-canary would be one weighted service. A Service backend
// is named with its port and a digest of its configuration, which keeps two apart.
func checkTraefikBackends(objects []snapshotObject) error {
	byKey := map[string]string{}
	for _, o := range objects {
		if objectString(o.Manifest, "kind") != "IngressRoute" {
			continue
		}
		meta, _ := o.Manifest["metadata"].(map[string]any)
		namespace := objectString(meta, "namespace")
		for _, r := range ingressRoutes(o.Manifest) {
			services, _ := r["services"].([]any)
			for _, svc := range services {
				m, _ := svc.(map[string]any)
				kind, name := objectString(m, "kind"), objectString(m, "name")
				if kind != "TraefikService" {
					continue
				}
				ns := objectString(m, "namespace")
				if ns == "" {
					ns = namespace
				}
				id := kind + " " + ns + "/" + name
				key := kind + " " + traefikNormalize(ns+"-"+name)
				if other, ok := byKey[key]; ok && other != id {
					return fmt.Errorf("%w: Traefik takes %s and %s for one backend", ErrSnapshotInvalid, other, id)
				}
				byKey[key] = id
			}
		}
	}
	return nil
}

// traefikNormalize is Traefik's provider.Normalize: the runs of letters and digits of name,
// joined by '-'.
func traefikNormalize(name string) string {
	return strings.Join(strings.FieldsFunc(name, func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsNumber(c) }), "-")
}

// SnapshotOperatorLevel is the operator level a snapshot requires, which the API records
// beside the revision (spec.operatorLevel, formal/delivery/OperatorUpgrade.tla): 2 when a
// canary unit is in it, which an operator that runs no canary must not act on, 1 otherwise.
// It reads the bytes alone, so the same snapshot always requires the same level.
func SnapshotOperatorLevel(raw []byte) (int, error) {
	var s snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrSnapshotInvalid, err)
	}
	if s.SchemaVersion != SnapshotSchemaVersion {
		return 0, fmt.Errorf("%w: schema version %d, this renderer writes %d", ErrSnapshotInvalid, s.SchemaVersion, SnapshotSchemaVersion)
	}
	for _, r := range s.Roots {
		if r.Unit == snapshotUnitCanary {
			return 2, nil
		}
	}
	return 1, nil
}

// appSnapshot is the roots of one app and its objects, each under its unit.
func appSnapshot(ri renderScope, progressive, canaryCell bool, app AppManifestInput, docs []K8sDoc) ([]snapshotRoot, []snapshotObject, error) {
	component := resourceName(ri.ProjectID, app.Name)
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
		if m["kind"] == "IngressRoute" {
			setRoutePriority(m, stableRoutePriority)
		}
		root := ""
		if doc.Kind == "Certificate" {
			// The cell keeps a Certificate's name from one revision to the next, since a new one
			// would issue the certificate again, and applies an object only on the root that
			// controls it. The component's root is the one every revision of the component
			// shares: on a routes or domain root, a revision that changes a route (a pause) would
			// find the Certificate controlled by the root of the revision before (#2055). The
			// component's content leaves it out, so its spec is written in place.
			objects = append(objects, snapshotObject{Root: component, Manifest: m})
			continue
		}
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
	pinned, err := pinnedSecretObjects(ri, app)
	if err != nil {
		return nil, nil, err
	}
	// The workload's content need not digest them: the Deployment mounts each by a name
	// that holds its version, and a version never changes.
	for _, m := range pinned {
		objects = append(objects, snapshotObject{Root: workload, Manifest: m})
	}
	if appType == ServiceTypeServer && !isScaleToZero(app.Autoscaling) {
		revision, err := revisionMiddleware(ri, app, component, objects)
		if err != nil {
			return nil, nil, err
		}
		if revision != nil {
			objects = append(objects, snapshotObject{Root: workload, Manifest: revision})
		}
	}

	componentContent, err := digestJSON(componentIdentity{App: app.Name, Type: appType})
	if err != nil {
		return nil, nil, err
	}
	workloadContent, err := workloadDigest(workloadObjects)
	if err != nil {
		return nil, nil, err
	}
	floor, err := workloadFloor(workloadObjects)
	if err != nil {
		return nil, nil, err
	}
	delivery, reason := snapshotDeliveryDirect, ""
	switch {
	case ri.Paused:
		reason = snapshotDirectPaused
	case !progressive:
		reason = snapshotDirectEnvironment
	case appType == ServiceTypeWorker:
		reason = snapshotDirectWorker
	case isScaleToZero(app.Autoscaling):
		reason = snapshotDirectScaleToZero
	case !canaryCell:
		reason = snapshotDirectCellLevel
	default:
		delivery = snapshotDeliveryProgressive
	}
	roots := []snapshotRoot{
		{Name: component, Unit: snapshotUnitComponent, Content: componentContent, RefersTo: []string{}},
		{
			Name: workload, Unit: snapshotUnitWorkload, Content: workloadContent, RefersTo: []string{component},
			Role: appType, MinReplicas: &floor, Delivery: delivery, DirectReason: reason,
		},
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
	if delivery == snapshotDeliveryProgressive {
		root, canaryObjects, err := canaryUnit(ri, app, routes, objects, domains)
		if err != nil {
			return nil, nil, err
		}
		roots = append(roots, root)
		objects = append(objects, canaryObjects...)
	}
	for _, r := range roots {
		if len(r.Name) > 63 || !snapshotRootName.MatchString(r.Name) {
			return nil, nil, fmt.Errorf("%w: unit name %q is not a DNS label of at most 63 characters", ErrSnapshotInvalid, r.Name)
		}
	}
	return roots, objects, nil
}

// canaryContent is what a canary's content digests: its objects and its steps.
type canaryContent struct {
	Objects []map[string]any `json:"objects"`
	Steps   []int64          `json:"steps"`
}

// canaryUnit is the canary of a server: a weighted route for each stable route of the app,
// its default one and one per custom domain, and the analysis when Prometheus is there.
func canaryUnit(ri renderScope, app AppManifestInput, routes string, objects []snapshotObject, domains map[string][]map[string]any) (snapshotRoot, []snapshotObject, error) {
	component := resourceName(ri.ProjectID, app.Name)
	name := component + "-canary"
	refersTo := []string{routes}
	for domain := range domains {
		refersTo = append(refersTo, domain)
	}
	slices.Sort(refersTo)
	var held []map[string]any
	for _, o := range objects {
		if o.Manifest["kind"] == "IngressRoute" && (o.Root == routes || domains[o.Root] != nil) {
			held = append(held, weightedRoute(o.Manifest, name))
		}
	}
	if len(held) == 0 {
		return snapshotRoot{}, nil, fmt.Errorf("%w: a canary of %s without a route to weigh", ErrSnapshotInvalid, component)
	}
	if ri.PrometheusAddress != "" {
		m, err := snapshotManifestOf(buildCanaryAnalysis(ri, app, name))
		if err != nil {
			return snapshotRoot{}, nil, err
		}
		held = append(held, m)
	}
	steps := canarySnapshotSteps(ri.Plan)
	sorted := slices.Clone(held)
	slices.SortFunc(sorted, func(a, b map[string]any) int {
		return compareSnapshotObjects(snapshotObject{Manifest: a}, snapshotObject{Manifest: b})
	})
	content, err := digestJSON(canaryContent{Objects: sorted, Steps: steps})
	if err != nil {
		return snapshotRoot{}, nil, err
	}
	out := make([]snapshotObject, 0, len(held))
	for _, m := range held {
		out = append(out, snapshotObject{Root: name, Manifest: m})
	}
	return snapshotRoot{Name: name, Unit: snapshotUnitCanary, Content: content, RefersTo: refersTo, Steps: steps}, out, nil
}

// RevisionHeader is the response header that names the workload instance a route served a
// request from. The cell's RevisionHeader (operators/internal/celldelivery) is the same name.
const RevisionHeader = "X-LoopScale-Revision"

// revisionMiddlewareName names a server's revision Middleware.
func revisionMiddlewareName(resName string) string { return resName + "-revision" }

// revisionMiddleware is the revision Middleware of a server whose stable routes lead to its
// Service, in the server's workload unit, and the last Middleware of each of those routes.
// It writes RevisionHeader on every response, over any value the app sent, with no value
// here: the cell gives it the revision the workload's instance was created for, and the
// reference goes to the instance the route leads to, so a response tells which instance
// served it, and the cell retires a replaced instance only once every router answers from
// the new one. The workload's content digests only its Deployment, so the Middleware changes
// no instance. A header Middleware sets the headers it names and no other, so the CSP nonce an
// app sends stays (#59). Nil when the server has no stable route.
//
// A server that scales to zero has none: its routes lead to the KEDA interceptor, and the
// header of the route would not tell where the interceptor sent the request (#1711).
func revisionMiddleware(ri renderScope, app AppManifestInput, component string, objects []snapshotObject) (map[string]any, error) {
	name := revisionMiddlewareName(component)
	routed := false
	for _, o := range objects {
		if o.Manifest["kind"] != "IngressRoute" {
			continue
		}
		for _, r := range ingressRoutes(o.Manifest) {
			list, _ := r["middlewares"].([]any)
			r["middlewares"] = append(list, map[string]any{"name": name, "namespace": ri.ns})
			routed = true
		}
	}
	if !routed {
		return nil, nil
	}
	return snapshotManifestOf(traefikMiddleware{
		APIVersion: "traefik.io/v1alpha1",
		Kind:       "Middleware",
		Metadata:   k8sMetadata{Name: name, Namespace: ri.ns, Labels: commonLabels(ri, app)},
		Spec:       traefikMiddlewareSpec{Headers: &traefikHeaders{CustomResponseHeaders: map[string]string{RevisionHeader: ""}}},
	})
}

// weightedRoute is the weighted route of the stable route stable: the same hosts, entry
// points, middlewares and TLS, named after it with -canary, at the weighted priority, to the
// TraefikService weighted.
func weightedRoute(stable map[string]any, weighted string) map[string]any {
	m := deepCopyJSON(stable).(map[string]any)
	meta := m["metadata"].(map[string]any)
	meta["name"] = objectName(stable) + "-canary"
	// The route is the canary's, not the domain's: the cell must not take it for one.
	if annotations, ok := meta["annotations"].(map[string]any); ok {
		delete(annotations, customDomainAnnotation)
		if len(annotations) == 0 {
			delete(meta, "annotations")
		}
	}
	setRoutePriority(m, weightedRoutePriority)
	for _, r := range ingressRoutes(m) {
		r["services"] = []any{map[string]any{"kind": "TraefikService", "name": weighted}}
		// The weighted route splits the requests between two instances: a header that names
		// one of them would be false for the others, so the revision Middleware stays off it.
		r["middlewares"] = withoutRevision(r["middlewares"])
		if list, _ := r["middlewares"].([]any); len(list) == 0 {
			delete(r, "middlewares")
		}
	}
	return m
}

// withoutRevision is a route's Middlewares without a revision Middleware.
func withoutRevision(v any) []any {
	list, _ := v.([]any)
	out := make([]any, 0, len(list))
	for _, mw := range list {
		if ref, ok := mw.(map[string]any); ok {
			if name, _ := ref["name"].(string); strings.HasSuffix(name, "-revision") {
				continue
			}
		}
		out = append(out, mw)
	}
	return out
}

func ingressRoutes(m map[string]any) []map[string]any {
	spec, _ := m["spec"].(map[string]any)
	list, _ := spec["routes"].([]any)
	out := make([]map[string]any, 0, len(list))
	for _, r := range list {
		if route, ok := r.(map[string]any); ok {
			out = append(out, route)
		}
	}
	return out
}

func setRoutePriority(m map[string]any, priority int64) {
	for _, r := range ingressRoutes(m) {
		r["priority"] = json.Number(strconv.FormatInt(priority, 10))
	}
}

// buildCanaryAnalysis is the AnalysisTemplate of a canary: the success rate of the candidate
// the operator names in canaryAnalysisArg.
func buildCanaryAnalysis(ri renderScope, app AppManifestInput, name string) analysisTemplate {
	return analysisTemplate{
		APIVersion: "argoproj.io/v1alpha1",
		Kind:       "AnalysisTemplate",
		Metadata:   k8sMetadata{Name: name, Namespace: ri.ns, Labels: commonLabels(ri, app)},
		Spec: analysisTemplateSpec{
			Args:    []analysisTemplateArg{{Name: canaryAnalysisArg}},
			Metrics: []analysisTemplateMetric{canarySuccessRate(ri, "{{args."+canaryAnalysisArg+"}}")},
		},
	}
}

// canarySnapshotSteps are the candidate's weights at each step of a canary of plan: 0, the
// weights of the plan's steps, and 100.
func canarySnapshotSteps(plan string) []int64 {
	steps := []int64{0}
	for _, step := range canaryStepsForPlan(plan, "", 100) {
		if step.SetWeight != nil {
			steps = append(steps, int64(*step.SetWeight))
		}
	}
	return append(steps, 100)
}

// workloadFloor is the fewest replicas the scale admission lets a workload run
// (operators/internal/scalebounds, BoundsOf): its ScaledObject's minReplicaCount, 0 when it
// is not set, or else its Deployment's replicas.
func workloadFloor(objects []map[string]any) (int64, error) {
	count := func(m map[string]any, field string) (int64, bool, error) {
		spec, _ := m["spec"].(map[string]any)
		v, ok := spec[field]
		if !ok {
			return 0, false, nil
		}
		n, isNumber := v.(json.Number)
		if !isNumber {
			return 0, false, fmt.Errorf("%w: %s %s: spec.%s is %v", ErrSnapshotInvalid, m["kind"], objectName(m), field, v)
		}
		i, err := n.Int64()
		if err != nil || i < 0 {
			return 0, false, fmt.Errorf("%w: %s %s: spec.%s is %v", ErrSnapshotInvalid, m["kind"], objectName(m), field, v)
		}
		return i, true, nil
	}
	for _, m := range objects {
		if m["kind"] == "ScaledObject" {
			// KEDA reconciles a ScaledObject of at most MaxScaledObjectName characters, and the
			// cell reads its counts as int32 (scalebounds.BoundsOf).
			if name := objectName(m); len(name) > MaxScaledObjectName {
				return 0, fmt.Errorf("%w: ScaledObject %s has %d characters, KEDA reconciles at most %d", ErrSnapshotInvalid, name, len(name), MaxScaledObjectName)
			}
			for _, field := range []string{"maxReplicaCount", "idleReplicaCount"} {
				if n, _, err := count(m, field); err != nil || n > math.MaxInt32 {
					return 0, fmt.Errorf("%w: ScaledObject %s: spec.%s is not a replica count (%d, %v)", ErrSnapshotInvalid, objectName(m), field, n, err)
				}
			}
			n, _, err := count(m, "minReplicaCount")
			if err == nil && n > math.MaxInt32 {
				err = fmt.Errorf("%w: ScaledObject %s: spec.minReplicaCount %d is not a replica count", ErrSnapshotInvalid, objectName(m), n)
			}
			// KEDA's CRD refuses a minimum above the maximum.
			if maximum, set, _ := count(m, "maxReplicaCount"); err == nil && set && n > maximum {
				err = fmt.Errorf("%w: ScaledObject %s: minReplicaCount %d is above maxReplicaCount %d", ErrSnapshotInvalid, objectName(m), n, maximum)
			}
			return n, err
		}
	}
	for _, m := range objects {
		if m["kind"] == "Deployment" {
			n, ok, err := count(m, "replicas")
			if err == nil && n > math.MaxInt32 {
				err = fmt.Errorf("%w: Deployment %s: spec.replicas %d is not a replica count", ErrSnapshotInvalid, objectName(m), n)
			}
			if err == nil && !ok {
				err = fmt.Errorf("%w: Deployment %s has neither replicas nor a ScaledObject", ErrSnapshotInvalid, objectName(m))
			}
			return n, err
		}
	}
	return 0, fmt.Errorf("%w: a workload without a Deployment", ErrSnapshotInvalid)
}

func objectString(m map[string]any, key string) string { s, _ := m[key].(string); return s }

func objectName(m map[string]any) string {
	meta, _ := m["metadata"].(map[string]any)
	return objectString(meta, "name")
}

// snapshotManifestOf is a document the snapshot builds itself, as snapshotManifest reads one.
func snapshotManifestOf(v any) (map[string]any, error) {
	raw, err := sigsyaml.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("manifests: marshal %T: %w", v, err)
	}
	return snapshotManifest(K8sDoc{YAML: string(raw)})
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

// The cell names each object after its root (operators/internal/celldelivery, InstanceName): a
// hyphen and 8 hex digits more than the name the render gives it. A Certificate keeps its
// name, and so do a component unit's objects.
const (
	instanceSuffixLength = 9
	// MaxInstanceBaseName is the longest name of an object the cell names per root, so that
	// its instance name stays a DNS label.
	MaxInstanceBaseName = 63 - instanceSuffixLength
	// maxSubdomainName is the longest DNS subdomain, the name of an ExternalSecret and of
	// the Secret it writes.
	maxSubdomainName = 253
)

// checkInstanceNames refuses a render whose objects the cell could not name per root. A
// ScaledObject's name in the cell is its Deployment's instance name with the ScaledObject
// suffix, so its own name here is bound by what KEDA reconciles, less the instance suffix.
func checkInstanceNames(s snapshot) error {
	units := map[string]string{}
	for _, r := range s.Roots {
		units[r.Name] = r.Unit
	}
	for _, o := range s.Objects {
		kind, name := objectString(o.Manifest, "kind"), objectName(o.Manifest)
		if kind == "Certificate" || units[o.Root] == snapshotUnitComponent {
			continue
		}
		limit := MaxInstanceBaseName
		switch kind {
		case "ScaledObject":
			limit = MaxScaledObjectName - instanceSuffixLength
		case "ExternalSecret":
			// It, and the Secret it writes, are DNS subdomains.
			limit = maxSubdomainName - instanceSuffixLength
		}
		if len(name) > limit {
			return fmt.Errorf("%w: %s %s has %d characters; the cell names it per root, which leaves at most %d", ErrSnapshotInvalid, kind, name, len(name), limit)
		}
	}
	return nil
}
