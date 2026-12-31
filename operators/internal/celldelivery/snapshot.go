// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utiljson "k8s.io/apimachinery/pkg/util/json"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
	"github.com/getloopscale/loop-runtime/operators/internal/typematrix"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// SnapshotSchemaVersion is the version of the snapshot format this cell reads. The API's
// renderer writes the snapshot (getloopscale/loop-runtime#1397); the shared fixtures in
// api/internal/manifests/testdata/cell-snapshot are what both sides test against.
const SnapshotSchemaVersion = 1

// MaxCanonicalSnapshotBytes bounds a snapshot's canonical bytes, what ParseSnapshot reads:
// the release carries them in an encoding within cellapi.MaxSnapshotBytes, and they decode to
// at most cellapi.MaxDecodedSnapshotBytes, which the cell operator's memory budget sets.
const MaxCanonicalSnapshotBytes = cellapi.MaxDecodedSnapshotBytes

var (
	// ErrSnapshotVersion is a snapshot of a schema version this cell does not read. Nothing
	// of it is applied.
	ErrSnapshotVersion = errors.New("snapshot schema version is not one this cell reads")
	// ErrSnapshotInvalid is a snapshot that breaks the format.
	ErrSnapshotInvalid = errors.New("snapshot is not valid")
	// ErrSnapshotNotCanonical is a snapshot whose bytes are not the canonical encoding of
	// what they hold: two encodings of one content would have two digests.
	ErrSnapshotNotCanonical = errors.New("snapshot is not canonically encoded")
)

// Snapshot is a revision's content, as the API's delivery outbox holds it: the ownership
// roots of the revision and the objects that hang from each.
type Snapshot struct {
	SchemaVersion int `json:"schemaVersion"`
	// Roots are sorted by name.
	Roots []SnapshotRoot `json:"roots"`
	// Objects are sorted by root, apiVersion, kind and name.
	Objects []SnapshotObject `json:"objects"`
}

// SnapshotRoot is one unit of the revision. Its name is the unit's identity in the
// environment, stable across revisions; two revisions with the same name and content reuse
// its root.
//
// The fields after RefersTo belong to one unit each and are absent elsewhere. Their order is
// the order the API's renderer writes them (api/internal/manifests snapshotRoot), which the
// canonical encoding follows.
type SnapshotRoot struct {
	Name    string                      `json:"name"`
	Unit    loopruntimev1.OwnershipUnit `json:"unit"`
	Content string                      `json:"content"`
	// RefersTo are the roots of the same snapshot this one uses, sorted.
	RefersTo []string `json:"refersTo"`
	// Role is a workload's: RoleServer or RoleWorker.
	Role string `json:"role,omitempty"`
	// MinReplicas is a workload's floor: the minimum the scale admission holds it to, its
	// ScaledObject's (scalebounds.BoundsOf) when it has one, its Deployment's replicas
	// otherwise.
	MinReplicas *int64 `json:"minReplicas,omitempty"`
	// Delivery is a workload's: DeliveryDirect or DeliveryProgressive. A progressive
	// workload is promoted by the canary root that refers to its routes.
	Delivery string `json:"delivery,omitempty"`
	// DirectReason is why a workload is delivered directly: DirectEnvironment, or, in an
	// environment that runs canaries, DirectScaleToZero, DirectWorker, DirectCellLevel or
	// DirectPaused. Required for a direct workload, absent from a progressive one.
	DirectReason string `json:"directReason,omitempty"`
	// Steps are a canary's: the candidate's weight at each step, in percent, strictly
	// ascending from 0 to 100.
	Steps []int64 `json:"steps,omitempty"`
}

// The values of a workload root's fields.
const (
	RoleServer = "server"
	RoleWorker = "worker"

	DeliveryDirect      = "direct"
	DeliveryProgressive = "progressive"

	// DirectEnvironment: the environment runs no canary. Every workload of the snapshot is
	// then delivered directly for this reason.
	DirectEnvironment = "environment"
	// DirectScaleToZero: a server that scales to zero has no canary (§6.8 of the plan): the
	// HTTP add-on routes to a Service, never to a weighted TraefikService.
	DirectScaleToZero = "scaleToZero"
	// DirectWorker: a worker receives no traffic to weigh.
	DirectWorker = "worker"
	// DirectCellLevel: the environment runs canaries and this cell's operator does not
	// (OperatorLevel): a server with a floor is then delivered directly.
	DirectCellLevel = "cellLevel"
	// DirectPaused: the revision pauses the environment: every workload is delivered
	// directly, at the floor it resumes to, its canonical ScaledObject at the paused count
	// of zero, and no canary runs beside it.
	DirectPaused = cellapi.DirectReasonPaused
)

// OperatorLevel is the level this operator runs: 1, the direct delivery. A canary unit
// requires CanaryOperatorLevel, and the operator runs no canary yet, so it acts on no
// snapshot that holds one (formal/delivery/OperatorUpgrade.tla, CheckRequired). The agent
// announces it to the API in #1894.
const OperatorLevel = 1

// CanaryOperatorLevel is the level a snapshot with a canary unit requires.
const CanaryOperatorLevel = 2

// SnapshotObject is one object of the revision and the root it hangs from. The manifest has
// no owner references and no environment labels: the cell sets both.
type SnapshotObject struct {
	Root     string         `json:"root"`
	Manifest map[string]any `json:"manifest"`
}

var (
	digestPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	rootNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	units           = []loopruntimev1.OwnershipUnit{
		loopruntimev1.OwnershipUnitComponent, loopruntimev1.OwnershipUnitWorkload, loopruntimev1.OwnershipUnitCanary,
		loopruntimev1.OwnershipUnitRoutes, loopruntimev1.OwnershipUnitDomain,
	}
)

// RequiredOperatorLevel is the operator level a snapshot's canonical bytes require, read
// from the units of its roots alone, as the API reads it (manifests.SnapshotOperatorLevel):
// CanaryOperatorLevel when a canary unit is in it, 1 otherwise. It does not check the rest of
// the snapshot, which ParseSnapshot does, nor its size, which cellapi.DecodeSnapshot bounds;
// bytes whose roots do not decode are ErrSnapshotInvalid.
func RequiredOperatorLevel(raw []byte) (int, error) {
	var units struct {
		Roots []struct {
			Unit loopruntimev1.OwnershipUnit `json:"unit"`
		} `json:"roots"`
	}
	if err := json.Unmarshal(raw, &units); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrSnapshotInvalid, err)
	}
	for _, r := range units.Roots {
		if r.Unit == loopruntimev1.OwnershipUnitCanary {
			return CanaryOperatorLevel, nil
		}
	}
	return 1, nil
}

// ParseSnapshot reads a snapshot's canonical bytes (cellapi.DecodeSnapshot decodes a
// release's). The schema version is read first, and any version but
// SnapshotSchemaVersion is ErrSnapshotVersion. The rest must decode with no unknown field,
// hold valid roots and objects, and be the canonical encoding of what it holds
// (EncodeSnapshot), byte for byte.
func ParseSnapshot(raw []byte) (Snapshot, error) {
	if len(raw) > MaxCanonicalSnapshotBytes {
		return Snapshot{}, fmt.Errorf("%w: %d bytes, at most %d", ErrSnapshotInvalid, len(raw), MaxCanonicalSnapshotBytes)
	}
	var head struct {
		SchemaVersion *int `json:"schemaVersion"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return Snapshot{}, fmt.Errorf("%w: %w", ErrSnapshotInvalid, err)
	}
	if head.SchemaVersion == nil {
		return Snapshot{}, fmt.Errorf("%w: no schemaVersion", ErrSnapshotVersion)
	}
	if *head.SchemaVersion != SnapshotSchemaVersion {
		return Snapshot{}, fmt.Errorf("%w: version %d, this cell reads %d", ErrSnapshotVersion, *head.SchemaVersion, SnapshotSchemaVersion)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	var s Snapshot
	if err := dec.Decode(&s); err != nil {
		return Snapshot{}, fmt.Errorf("%w: %w", ErrSnapshotInvalid, err)
	}
	if dec.More() {
		return Snapshot{}, fmt.Errorf("%w: data after the snapshot", ErrSnapshotInvalid)
	}
	if err := s.validate(); err != nil {
		return Snapshot{}, err
	}
	canonical, err := EncodeSnapshot(s)
	if err != nil {
		return Snapshot{}, err
	}
	if !bytes.Equal(canonical, raw) {
		return Snapshot{}, ErrSnapshotNotCanonical
	}
	return s, nil
}

// EncodeSnapshot is the canonical encoding of a snapshot: encoding/json over the fixed
// fields above, map keys sorted, no insignificant space, numbers as written.
func EncodeSnapshot(s Snapshot) ([]byte, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("encode snapshot: %w", err)
	}
	return b, nil
}

// renderedKinds are the kinds a snapshot may hold: those of a renderer contract of the type
// matrix, at the version it pins. Anything else, a Secret first of all, is refused before
// the operator applies any object of the revision, so a release never carries a value.
var renderedKinds = func() map[schema.GroupVersionKind]bool {
	m, err := typematrix.Read()
	if err != nil {
		panic(err)
	}
	out := map[schema.GroupVersionKind]bool{}
	for _, c := range m.ContractsOf(typematrix.OriginRenderer) {
		k, ok := m.Kind(c.Group, c.Kind)
		if !ok {
			panic(fmt.Sprintf("celldelivery: the renderer contract of %s/%s has no kind", c.Group, c.Kind))
		}
		out[schema.GroupVersionKind{Group: k.Group, Version: k.Version, Kind: k.Kind}] = true
	}
	return out
}()

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrSnapshotInvalid, fmt.Sprintf(format, args...))
}

func (s Snapshot) validate() error {
	// No root at all is the revision that removes the environment's last app: the cell
	// prepares nothing and, once the core activates it, retires what the confirmed revision
	// ran. The core alone decides whether an empty revision may be activated.
	if s.Roots == nil {
		return invalid("roots must be a list")
	}
	known := map[string]SnapshotRoot{}
	for i, r := range s.Roots {
		if !rootNamePattern.MatchString(r.Name) || len(r.Name) > 63 {
			return invalid("root %q: the name is not a DNS label", r.Name)
		}
		if i > 0 && s.Roots[i-1].Name >= r.Name {
			return invalid("roots are not sorted by name, or %q repeats", r.Name)
		}
		if !slices.Contains(units, r.Unit) {
			return invalid("root %s: unit %q is not one of %v", r.Name, r.Unit, units)
		}
		if !digestPattern.MatchString(r.Content) {
			return invalid("root %s: content %q is not a hex SHA-256", r.Name, r.Content)
		}
		if r.RefersTo == nil || !slices.IsSorted(r.RefersTo) || len(slices.Compact(slices.Clone(r.RefersTo))) != len(r.RefersTo) {
			return invalid("root %s: refersTo must be a sorted list without repeats", r.Name)
		}
		known[r.Name] = r
	}
	for _, r := range s.Roots {
		for _, ref := range r.RefersTo {
			if _, ok := known[ref]; !ok {
				return invalid("root %s refers to %s, which the snapshot does not hold", r.Name, ref)
			}
		}
	}
	if cycle := referenceCycle(known); cycle != "" {
		return invalid("the references of the roots form a cycle through %s", cycle)
	}
	if err := s.validateUnits(known); err != nil {
		return err
	}
	if s.Objects == nil {
		return invalid("objects must be a list")
	}
	// An object is one group, kind, namespace and name, whatever version names it: two
	// entries for it would hang it from two roots.
	held := map[[4]string]string{}
	for i, o := range s.Objects {
		if _, ok := known[o.Root]; !ok {
			return invalid("object %d names root %q, which the snapshot does not hold", i, o.Root)
		}
		u := unstructured.Unstructured{Object: o.Manifest}
		if u.GetAPIVersion() == "" || u.GetKind() == "" || u.GetName() == "" {
			return invalid("object %d of root %s has no apiVersion, kind or name", i, o.Root)
		}
		if gvk := u.GroupVersionKind(); !renderedKinds[gvk] {
			return invalid("%s %s: the renderer does not emit %s at %s", u.GetKind(), u.GetName(), gvk.GroupKind(), u.GetAPIVersion())
		}
		if u.GroupVersionKind().GroupKind() == kindIngressRoute && !namesTheCellsEntryPoints(o.Manifest) {
			return invalid("IngressRoute %s: its entry points must be a non-empty list of %v", u.GetName(), cellapi.IngressEntryPoints())
		}
		// Read from the map: GetOwnerReferences drops a list it cannot convert.
		if _, ok, _ := unstructured.NestedFieldNoCopy(o.Manifest, "metadata", "ownerReferences"); ok {
			return invalid("%s %s carries owner references: the cell sets the root as its owner", u.GetKind(), u.GetName())
		}
		for _, key := range []string{TenantIDLabel, ProjectIDLabel, EnvironmentUIDLabel} {
			if _, ok, _ := unstructured.NestedFieldNoCopy(o.Manifest, "metadata", "labels", key); ok {
				return invalid("%s %s carries label %s: the cell sets the environment's labels", u.GetKind(), u.GetName(), key)
			}
		}
		// The stable route of a component with no confirmed instance leads to the candidate's
		// Service before the core activates it: only pods that passed their readiness may
		// take its traffic (formal/delivery/FirstRoute.tla).
		if publish, _, _ := unstructured.NestedBool(o.Manifest, "spec", "publishNotReadyAddresses"); u.GetKind() == "Service" && publish {
			return invalid("Service %s publishes the addresses of pods that are not ready", u.GetName())
		}
		if n, ok := nonCanonicalNumber(o.Manifest); ok {
			return invalid("%s %s holds the number %s: numbers are integers written in their shortest form", u.GetKind(), u.GetName(), n)
		}
		id := [4]string{u.GroupVersionKind().Group, u.GetKind(), u.GetNamespace(), u.GetName()}
		if first, ok := held[id]; ok {
			return invalid("%s %s is held twice, under roots %s and %s", u.GetKind(), u.GetName(), first, o.Root)
		}
		held[id] = o.Root
		if i > 0 && compareObjects(s.Objects[i-1], o) >= 0 {
			return invalid("objects are not sorted by root, apiVersion, kind and name, or %s %s repeats", u.GetKind(), u.GetName())
		}
	}
	if err := s.validateFloors(); err != nil {
		return err
	}
	return s.validateCanaryRoutes(known)
}

// namesTheCellsEntryPoints says whether an IngressRoute names its entry points, each one the
// cell serves tenant routes on. Traefik attaches a route that names none to every entry point
// it has, so an absent or empty list is refused like an unknown name.
func namesTheCellsEntryPoints(m map[string]any) bool {
	eps, ok, _ := unstructured.NestedFieldNoCopy(m, "spec", "entryPoints")
	list, isList := eps.([]any)
	if !ok || !isList || len(list) == 0 {
		return false
	}
	for _, ep := range list {
		name, isName := ep.(string)
		if !isName || !cellapi.IsIngressEntryPoint(name) {
			return false
		}
	}
	return true
}

// manifestName is the metadata.name of a manifest, for errors.
func manifestName(m map[string]any) string {
	name, _, _ := unstructured.NestedString(m, "metadata", "name")
	return name
}

// validateCanaryRoutes checks the objects of each canary. For each stable IngressRoute of the
// routes and domains it weighs, the canary holds one weighted IngressRoute with the same spec but
// for the backend and a higher priority, so the weighted route takes the same requests first.
// Every weighted route goes to the canary's own TraefikService, which bears the canary root's
// name. Beside them a canary holds at most one AnalysisTemplate and nothing else.
func (s Snapshot) validateCanaryRoutes(known map[string]SnapshotRoot) error {
	// The revision Middlewares: those a workload holds (Rewrite). A stable route ends with its
	// workload's; the weighted route, which splits the requests between two instances, has
	// none, so a response never names an instance that did not serve it.
	revision := map[string]bool{}
	for _, o := range s.Objects {
		if kind, _ := o.Manifest["kind"].(string); kind == "Middleware" && known[o.Root].Unit == loopruntimev1.OwnershipUnitWorkload {
			revision[manifestName(o.Manifest)] = true
		}
	}
	// shape is an IngressRoute's spec without each route's backend and priority, and, for a
	// stable route, without its revision Middleware, as JSON.
	shape := func(m map[string]any, stable bool) (string, []map[string]any, error) {
		spec, _, _ := unstructured.NestedMap(m, "spec")
		var routes []map[string]any
		list, _ := spec["routes"].([]any)
		for _, r := range list {
			route, ok := r.(map[string]any)
			if !ok {
				return "", nil, invalid("IngressRoute %s holds a route that is not an object", manifestName(m))
			}
			routes = append(routes, route)
		}
		bares := make([]any, 0, len(routes))
		for _, route := range routes {
			bare := maps.Clone(route)
			delete(bare, "services")
			delete(bare, "priority")
			if mws, _ := bare["middlewares"].([]any); stable && len(mws) > 0 {
				if last, _ := mws[len(mws)-1].(map[string]any); revision[fmt.Sprint(last["name"])] {
					if mws = mws[:len(mws)-1]; len(mws) == 0 {
						delete(bare, "middlewares")
					} else {
						bare["middlewares"] = mws
					}
				}
			}
			bares = append(bares, bare)
		}
		spec["routes"] = bares
		raw, err := json.Marshal(spec)
		return string(raw), routes, err
	}
	priority := func(route map[string]any) int64 {
		n, _ := route["priority"].(json.Number)
		v, _ := n.Int64()
		return v
	}
	for _, c := range s.Roots {
		if c.Unit != loopruntimev1.OwnershipUnitCanary {
			continue
		}
		var stable, weighted []string
		var stableTop, weightedLow int64 = math.MinInt64, math.MaxInt64
		templates := 0
		for _, o := range s.Objects {
			kind, _ := o.Manifest["kind"].(string)
			ingress := kind == "IngressRoute"
			switch {
			case o.Root == c.Name && ingress:
				spec, routes, err := shape(o.Manifest, false)
				if err != nil {
					return err
				}
				if len(routes) == 0 {
					return invalid("canary %s: IngressRoute %s weighs no route", c.Name, manifestName(o.Manifest))
				}
				for _, route := range routes {
					services, _ := route["services"].([]any)
					var svc map[string]any
					if len(services) == 1 {
						svc, _ = services[0].(map[string]any)
					}
					if len(svc) != 2 || svc["kind"] != "TraefikService" || svc["name"] != c.Name {
						return invalid("canary %s: a weighted route goes to %v, not to the canary's TraefikService %s", c.Name, services, c.Name)
					}
					weightedLow = min(weightedLow, priority(route))
				}
				weighted = append(weighted, spec)
			case o.Root == c.Name && kind == "AnalysisTemplate":
				if templates++; templates > 1 {
					return invalid("canary %s holds two AnalysisTemplates", c.Name)
				}
			case o.Root == c.Name:
				return invalid("canary %s holds a %s: a canary holds weighted IngressRoutes and an AnalysisTemplate", c.Name, kind)
			case ingress && slices.Contains(c.RefersTo, o.Root):
				spec, routes, err := shape(o.Manifest, true)
				if err != nil {
					return err
				}
				for _, route := range routes {
					stableTop = max(stableTop, priority(route))
				}
				stable = append(stable, spec)
			}
		}
		slices.Sort(stable)
		slices.Sort(weighted)
		if len(stable) == 0 || !slices.Equal(stable, weighted) {
			return invalid("canary %s weighs the routes %q, its routes and domains route %q", c.Name, weighted, stable)
		}
		if weightedLow <= stableTop {
			return invalid("canary %s: a weighted route of priority %d does not come before a stable route of priority %d", c.Name, weightedLow, stableTop)
		}
	}
	return nil
}

// validateUnits checks the fields that belong to one unit, and the canary of each
// progressive workload.
func (s Snapshot) validateUnits(known map[string]SnapshotRoot) error {
	canaryOf := map[string]string{}
	routesOf := map[string]string{}
	for _, r := range s.Roots {
		workloadFields := r.Role != "" || r.MinReplicas != nil || r.Delivery != "" || r.DirectReason != ""
		if r.Unit != loopruntimev1.OwnershipUnitWorkload && workloadFields {
			return invalid("%s root %s carries the role, floor or delivery of a workload", r.Unit, r.Name)
		}
		if r.Unit != loopruntimev1.OwnershipUnitCanary && r.Steps != nil {
			return invalid("%s root %s carries the steps of a canary", r.Unit, r.Name)
		}
		switch r.Unit {
		case loopruntimev1.OwnershipUnitRoutes:
			if len(r.RefersTo) != 1 || known[r.RefersTo[0]].Unit != loopruntimev1.OwnershipUnitWorkload {
				return invalid("routes %s refer to %v, not to one workload", r.Name, r.RefersTo)
			}
			// One routes per workload, so a canary that weighs them weighs every route of it.
			if other, taken := routesOf[r.RefersTo[0]]; taken {
				return invalid("routes %s and %s both route workload %s", other, r.Name, r.RefersTo[0])
			}
			routesOf[r.RefersTo[0]] = r.Name
		case loopruntimev1.OwnershipUnitDomain:
			if len(r.RefersTo) != 1 || known[r.RefersTo[0]].Unit != loopruntimev1.OwnershipUnitRoutes {
				return invalid("domain %s refers to %v, not to one routes", r.Name, r.RefersTo)
			}
		case loopruntimev1.OwnershipUnitWorkload:
			if err := validateWorkload(r); err != nil {
				return err
			}
		case loopruntimev1.OwnershipUnitCanary:
			workload, err := validateCanary(r, known)
			if err != nil {
				return err
			}
			if other, ok := canaryOf[workload]; ok {
				return invalid("workload %s is promoted by two canaries, %s and %s", workload, other, r.Name)
			}
			canaryOf[workload] = r.Name
		}
	}
	// An environment runs canaries or not as a whole: either every workload is delivered
	// directly because of the environment, or none is.
	environment, other, cellLevel, paused, running := "", "", "", "", ""
	for _, r := range s.Roots {
		if r.Unit != loopruntimev1.OwnershipUnitWorkload {
			continue
		}
		if r.Delivery == DeliveryProgressive {
			if _, ok := canaryOf[r.Name]; !ok {
				return invalid("workload %s is progressive and no canary promotes it", r.Name)
			}
		}
		if r.DirectReason == DirectEnvironment {
			environment = r.Name
		} else {
			other = r.Name
		}
		if r.DirectReason == DirectCellLevel {
			cellLevel = r.Name
		}
		if r.DirectReason == DirectPaused {
			paused = r.Name
		} else {
			running = r.Name
		}
	}
	if environment != "" && other != "" {
		return invalid("workload %s is delivered directly because its environment runs no canary, and workload %s because it runs canaries", environment, other)
	}
	// A cell runs canaries or not as a whole too.
	if cellLevel != "" && len(canaryOf) > 0 {
		return invalid("workload %s is delivered directly because its cell runs no canary, and the snapshot holds a canary", cellLevel)
	}
	// A revision pauses the environment as a whole: every workload. No canary runs beside
	// them, since a canary weighs a progressive workload only.
	if paused != "" && running != "" {
		return invalid("workload %s is delivered directly because the revision pauses it, and workload %s is not paused", paused, running)
	}
	return nil
}

func validateWorkload(r SnapshotRoot) error {
	if r.Role != RoleServer && r.Role != RoleWorker {
		return invalid("workload %s: role %q is not %s or %s", r.Name, r.Role, RoleServer, RoleWorker)
	}
	if r.MinReplicas == nil || *r.MinReplicas < 0 {
		return invalid("workload %s: minReplicas must be a count of replicas", r.Name)
	}
	switch r.Delivery {
	case DeliveryDirect:
		switch r.DirectReason {
		case DirectEnvironment:
		case DirectScaleToZero:
			if r.Role != RoleServer || *r.MinReplicas != 0 {
				return invalid("workload %s: delivered directly to scale to zero, as a %s with a floor of %d", r.Name, r.Role, *r.MinReplicas)
			}
		case DirectWorker:
			if r.Role != RoleWorker {
				return invalid("workload %s: delivered directly as a worker, with role %s", r.Name, r.Role)
			}
		case DirectCellLevel:
			if r.Role != RoleServer || *r.MinReplicas == 0 {
				return invalid("workload %s: delivered directly because of the cell, as a %s with a floor of %d: only a server that serves would have a canary",
					r.Name, r.Role, *r.MinReplicas)
			}
		case DirectPaused:
			// Any workload: the revision pauses the environment as a whole.
		default:
			return invalid("workload %s: directReason %q is not %s, %s, %s, %s or %s", r.Name, r.DirectReason,
				DirectEnvironment, DirectScaleToZero, DirectWorker, DirectCellLevel, DirectPaused)
		}
	case DeliveryProgressive:
		if r.DirectReason != "" {
			return invalid("workload %s: a progressive delivery with directReason %q", r.Name, r.DirectReason)
		}
		if r.Role != RoleServer || *r.MinReplicas < 1 {
			return invalid("workload %s: a progressive delivery of a %s with a floor of %d: a canary needs a server that serves", r.Name, r.Role, *r.MinReplicas)
		}
	default:
		return invalid("workload %s: delivery %q is not %s or %s", r.Name, r.Delivery, DeliveryDirect, DeliveryProgressive)
	}
	return nil
}

// validateCanary checks a canary's steps and references, and returns the workload it
// promotes: the canary refers to one routes root, of that workload, and to domain roots.
func validateCanary(r SnapshotRoot, known map[string]SnapshotRoot) (string, error) {
	if len(r.Steps) < 2 || r.Steps[0] != 0 || r.Steps[len(r.Steps)-1] != 100 {
		return "", invalid("canary %s: steps %v must go from 0 to 100", r.Name, r.Steps)
	}
	for i := 1; i < len(r.Steps); i++ {
		if r.Steps[i] <= r.Steps[i-1] {
			return "", invalid("canary %s: steps %v must be strictly ascending", r.Name, r.Steps)
		}
	}
	routes := ""
	for _, ref := range r.RefersTo {
		switch known[ref].Unit {
		case loopruntimev1.OwnershipUnitRoutes:
			if routes != "" {
				return "", invalid("canary %s refers to two routes, %s and %s", r.Name, routes, ref)
			}
			routes = ref
		case loopruntimev1.OwnershipUnitDomain:
		default:
			return "", invalid("canary %s refers to %s root %s: a canary weighs routes and domains", r.Name, known[ref].Unit, ref)
		}
	}
	if routes == "" {
		return "", invalid("canary %s refers to no routes", r.Name)
	}
	// The canary weighs every route of its app: its routes, and each domain of those routes.
	want := []string{routes}
	for name, root := range known {
		if root.Unit == loopruntimev1.OwnershipUnitDomain && slices.Contains(root.RefersTo, routes) {
			want = append(want, name)
		}
	}
	slices.Sort(want)
	if !slices.Equal(r.RefersTo, want) {
		return "", invalid("canary %s refers to %v, the routes %s and their domains are %v", r.Name, r.RefersTo, routes, want)
	}
	// validateUnits checks the routes too, but the canary may come first.
	workloads := known[routes].RefersTo
	if len(workloads) != 1 {
		return "", invalid("canary %s weighs the routes %s, which refer to %v and not to one workload", r.Name, routes, workloads)
	}
	if w := known[workloads[0]]; w.Delivery != DeliveryProgressive {
		return "", invalid("canary %s weighs the routes %s of workload %s, which is not progressive", r.Name, routes, w.Name)
	}
	return workloads[0], nil
}

// validateFloors checks each workload's objects and its minReplicas: one Deployment, at most
// one ScaledObject, which scales that Deployment, and the floor of the ScaledObject, or the
// replicas of the Deployment when it has none.
func (s Snapshot) validateFloors() error {
	for _, r := range s.Roots {
		if r.Unit != loopruntimev1.OwnershipUnitWorkload {
			continue
		}
		var deployments, scaled []*unstructured.Unstructured
		for _, o := range s.Objects {
			if o.Root != r.Name {
				continue
			}
			u, err := typed(o.Manifest)
			if err != nil {
				return invalid("workload %s: %v", r.Name, err)
			}
			switch u.GroupVersionKind() {
			case scalebounds.ScaledObjectGVK:
				scaled = append(scaled, u)
			case deploymentGVK:
				deployments = append(deployments, u)
			}
		}
		if len(deployments) != 1 || len(scaled) > 1 {
			return invalid("workload %s holds %d Deployments and %d ScaledObjects: one Deployment and at most one ScaledObject", r.Name, len(deployments), len(scaled))
		}
		deployment := deployments[0]
		var floor int64
		if len(scaled) == 1 {
			so := scaled[0]
			var target, kind, apiVersion string
			for field, value := range map[string]*string{"name": &target, "kind": &kind, "apiVersion": &apiVersion} {
				v, _, err := unstructured.NestedString(so.Object, "spec", "scaleTargetRef", field)
				if err != nil {
					return invalid("workload %s: ScaledObject %s: scaleTargetRef.%s: %v", r.Name, so.GetName(), field, err)
				}
				*value = v
			}
			if target != deployment.GetName() || (kind != "" && kind != "Deployment") || (apiVersion != "" && apiVersion != "apps/v1") {
				return invalid("workload %s: ScaledObject %s scales %s %s %q, not Deployment %s", r.Name, so.GetName(), apiVersion, kind, target, deployment.GetName())
			}
			if want := scalebounds.ScaledObjectName(deployment.GetName()); so.GetName() != want {
				return invalid("workload %s: ScaledObject %s is not %s, the name the scale admission takes for Deployment %s", r.Name, so.GetName(), want, deployment.GetName())
			}
			b, ok, err := scalebounds.BoundsOf(so)
			if err != nil || !ok {
				return invalid("workload %s: the bounds of ScaledObject %s: %v", r.Name, so.GetName(), err)
			}
			// A paused workload keeps its floor, the one it resumes to: the paused count holds it
			// at zero, and a floor of zero would be a workload that scales to zero.
			if b.Paused != (r.DirectReason == DirectPaused) {
				return invalid("workload %s: ScaledObject %s is paused: %t, and the workload is delivered as paused: %t", r.Name, so.GetName(), b.Paused, r.DirectReason == DirectPaused)
			}
			if b.Paused {
				resumed := so.DeepCopy()
				annotations := resumed.GetAnnotations()
				delete(annotations, scalebounds.PausedReplicasAnnotation)
				resumed.SetAnnotations(annotations)
				if b, ok, err = scalebounds.BoundsOf(resumed); err != nil || !ok {
					return invalid("workload %s: the bounds of ScaledObject %s once resumed: %v", r.Name, so.GetName(), err)
				}
			}
			floor = int64(b.Min)
		} else {
			if r.DirectReason == DirectPaused {
				return invalid("workload %s is delivered as paused and no ScaledObject holds its Deployment at zero", r.Name)
			}
			replicas, ok, err := unstructured.NestedInt64(deployment.Object, "spec", "replicas")
			if err != nil || !ok {
				return invalid("workload %s: Deployment %s has neither replicas nor a ScaledObject", r.Name, deployment.GetName())
			}
			floor = replicas
		}
		if r.MinReplicas == nil {
			return invalid("workload %s declares no floor, its objects hold %d", r.Name, floor)
		}
		if *r.MinReplicas != floor {
			return invalid("workload %s declares a floor of %d, its objects hold %d", r.Name, *r.MinReplicas, floor)
		}
	}
	return nil
}

var deploymentGVK = schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}

// typed is a manifest of the snapshot as the API server's clients hold one: integers as
// int64, where the snapshot keeps them as written.
func typed(manifest map[string]any) (*unstructured.Unstructured, error) {
	raw, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := utiljson.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: m}, nil
}

// nonCanonicalNumber returns a number of v that is not an integer in its shortest form
// (-0, 1.0, 1e3, 01): one content, one encoding.
func nonCanonicalNumber(v any) (string, bool) {
	switch v := v.(type) {
	case json.Number:
		i, err := strconv.ParseInt(string(v), 10, 64)
		if err != nil || strconv.FormatInt(i, 10) != string(v) {
			return string(v), true
		}
	case map[string]any:
		for _, e := range v {
			if n, ok := nonCanonicalNumber(e); ok {
				return n, true
			}
		}
	case []any:
		for _, e := range v {
			if n, ok := nonCanonicalNumber(e); ok {
				return n, true
			}
		}
	}
	return "", false
}

func compareObjects(a, b SnapshotObject) int {
	ua, ub := unstructured.Unstructured{Object: a.Manifest}, unstructured.Unstructured{Object: b.Manifest}
	return cmp.Or(cmp.Compare(a.Root, b.Root), cmp.Compare(ua.GetAPIVersion(), ub.GetAPIVersion()),
		cmp.Compare(ua.GetKind(), ub.GetKind()), cmp.Compare(ua.GetName(), ub.GetName()))
}

// referenceCycle returns a root on a cycle of references, or "".
func referenceCycle(roots map[string]SnapshotRoot) string {
	const (
		unseen = iota
		open
		done
	)
	state := map[string]int{}
	var visit func(string) string
	visit = func(n string) string {
		switch state[n] {
		case open:
			return n
		case done:
			return ""
		}
		state[n] = open
		for _, ref := range roots[n].RefersTo {
			if c := visit(ref); c != "" {
				return c
			}
		}
		state[n] = done
		return ""
	}
	names := make([]string, 0, len(roots))
	for n := range roots {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		if c := visit(n); c != "" {
			return c
		}
	}
	return ""
}

// ErrNoRoot is an object whose root has no OwnershipRoot object yet.
var ErrNoRoot = errors.New("the object's root has no ownership root object")

// OwnedBy sets root as the controller owner of obj, replacing any owner reference obj
// carried, so the object's first write already hangs from its root: the garbage collector
// removes it when the root is deleted, and the foreground deletion of the root waits for
// it. A root without a UID has not been created, and is ErrNoRoot.
func OwnedBy(obj *unstructured.Unstructured, root *loopruntimev1.OwnershipRoot) error {
	if root.UID == "" || root.Name == "" {
		return fmt.Errorf("%s %s: %w", obj.GetKind(), obj.GetName(), ErrNoRoot)
	}
	if obj.GetNamespace() != root.Namespace {
		return fmt.Errorf("%s %s in %q cannot hang from root %s in %q: %w", obj.GetKind(), obj.GetName(), obj.GetNamespace(), root.Name, root.Namespace, ErrForeignNamespace)
	}
	yes := true
	obj.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: loopruntimev1.GroupVersion.String(), Kind: "OwnershipRoot",
		Name: root.Name, UID: root.UID, Controller: &yes, BlockOwnerDeletion: &yes,
	}})
	return nil
}

// ScaledDeployments names, for each workload root that holds a ScaledObject, the Deployment
// the ScaledObject scales. ParseSnapshot checked that a workload holds one Deployment and at
// most one ScaledObject, which scales that Deployment.
func (s Snapshot) ScaledDeployments() map[string]string {
	roots := map[string]bool{}
	for _, r := range s.Roots {
		if r.Unit == loopruntimev1.OwnershipUnitWorkload {
			roots[r.Name] = true
		}
	}
	scaled := map[string]string{}
	for _, o := range s.Objects {
		if !roots[o.Root] {
			continue
		}
		u, err := typed(o.Manifest)
		if err != nil || u.GroupVersionKind() != scalebounds.ScaledObjectGVK {
			continue
		}
		if target, _, _ := unstructured.NestedString(u.Object, "spec", "scaleTargetRef", "name"); target != "" {
			scaled[o.Root] = target
		}
	}
	return scaled
}

// LeaveReplicasToTheAutoscaler removes spec.replicas from obj, an object of root, when obj is
// the Deployment a ScaledObject of root scales (ScaledDeployments) and live, the stored
// Deployment, has replicas another writer set through an update: the HPA KEDA derives, which
// writes /scale. An apply that declared the field would conflict with that owner, or take the
// Deployment back to the rendered floor. Until then the apply keeps declaring the floor: a
// Deployment it creates starts there, and a field the apply owns alone and stops declaring
// would fall back to the API server's default of one replica.
//
// An entry of the operator's own writes (barrier.AttemptManager) is not the autoscaler's: the
// CREATE of a root (scalebounds.Chain.CreateRoot) sets the replicas it starts with, at zero
// while the environment is paused, and the next apply hands that entry to the apply's
// manager. An apply that does not declare the replicas, as the render of a scaled workload
// does not, then keeps the ones the Deployment holds until the autoscaler writes them: one
// that dropped a field its manager owned alone would take the Deployment to one replica, which
// the scale guard refuses while the pause holds it at zero.
//
// A Deployment no ScaledObject of root scales gives its replicas up the same way once another
// writer set them through an update: the HPA of a revision that is being given up, whose
// ScaledObject goes after the restore. Under the scale guard, a Deployment whose ScaledObject
// is there takes no count outside its bounds, and one without takes no change of count at
// all, so an apply that took them back would be refused, or would conflict with that writer,
// for good.
func LeaveReplicasToTheAutoscaler(obj *unstructured.Unstructured, root string, scaled map[string]string, live *appsv1.Deployment) {
	if obj.GroupVersionKind() != deploymentGVK || live == nil {
		return
	}
	if scaledByAnother(live) {
		unstructured.RemoveNestedField(obj.Object, "spec", "replicas")
		return
	}
	if scaled[root] != obj.GetName() {
		return
	}
	if _, declared, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "replicas"); !declared && live.Spec.Replicas != nil {
		_ = unstructured.SetNestedField(obj.Object, int64(*live.Spec.Replicas), "spec", "replicas")
	}
}

// ErrReplicasMoved is a Deployment whose replicas changed after an apply decided to keep them
// (LeaveReplicasToTheAutoscaler): the apply must read and decide again.
var ErrReplicasMoved = errors.New("the replicas of the deployment moved since the apply decided to keep them")

// KeepsReplicas checks, on the read an apply is conditional on, that the replicas an apply
// keeps (LeaveReplicasToTheAutoscaler, on an earlier read) are still the Deployment's: no
// other writer set them through an update since, and live holds replicas. An apply that kept
// an older count would take back a scale the autoscaler wrote in between.
func KeepsReplicas(live *appsv1.Deployment, replicas int64) error {
	if scaledByAnother(live) || live.Spec.Replicas == nil || int64(*live.Spec.Replicas) != replicas {
		return fmt.Errorf("%w: deployment %s/%s holds %v replicas, the apply keeps %d", ErrReplicasMoved, live.Namespace, live.Name, live.Spec.Replicas, replicas)
	}
	return nil
}

// scaledByAnother reports whether a writer other than the operator set live's replicas through
// an update: the HPA KEDA derives, through /scale.
func scaledByAnother(live *appsv1.Deployment) bool {
	for _, e := range live.ManagedFields {
		if e.Operation == metav1.ManagedFieldsOperationUpdate && !barrier.AttemptManager(e.Manager) && ownsReplicas(e) {
			return true
		}
	}
	return false
}

// ownsReplicas tells whether a managedFields entry holds spec.replicas.
func ownsReplicas(e metav1.ManagedFieldsEntry) bool {
	if e.FieldsV1 == nil {
		return false
	}
	// The API server writes FieldsV1; an entry it could not have written holds nothing.
	var fields map[string]any
	if err := json.Unmarshal(e.FieldsV1.Raw, &fields); err != nil {
		return false
	}
	spec, _ := fields["f:spec"].(map[string]any)
	_, ok := spec["f:replicas"]
	return ok
}
