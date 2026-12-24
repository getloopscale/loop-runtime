// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseprop

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// Params are what the manifests of a component need from the cell they run on.
type Params struct {
	Namespace string
	// Image is the pod image every workload runs, present on the nodes.
	Image string
}

// producer makes one object of a component's root, named after base. Each piece of the
// operator that adds an object to what a component runs registers its producer in producers,
// and every sequence then carries it: the oracle needs no change.
type producer struct {
	name string
	make func(p Params, c Component, base string) map[string]any
}

// producers are the objects of each component's root. Each is of a kind the type matrix
// (api/internal/manifests, objectContracts) says the renderer emits and the cell operator
// applies; TestProducersEmitOnlyRendererKinds reads the matrix to hold that.
var producers = []producer{
	{name: "budget", make: budget},
	{name: "service", make: service},
	{name: "workload", make: deployment},
	{name: "scaler", make: scaledObject},
}

// InvalidAt is the number of objects of an invalid component the API server stores before it
// refuses the invalid one, the workload, when they are created in the snapshot's order.
var InvalidAt = func() int {
	objs := Objects(Params{Namespace: "ns", Image: "image"}, Component{Name: "c", Template: "a", Scale: ScaleFixedOne, Invalid: true})
	return slices.IndexFunc(objs, func(o *unstructured.Unstructured) bool { return o.GetKind() == "Deployment" })
}()

// CollisionAt is the number of objects of a component the API server stores before the
// operator meets the third party's PodDisruptionBudget (BudgetName), in the snapshot's order.
var CollisionAt = func() int {
	objs := Objects(Params{Namespace: "ns", Image: "image"}, Component{Name: "c", Template: "a", Scale: ScaleFixedOne})
	return slices.IndexFunc(objs, func(o *unstructured.Unstructured) bool { return o.GetKind() == "PodDisruptionBudget" })
}()

// BudgetName is the name of a component's PodDisruptionBudget, the object a third party may
// hold before the component is applied.
func BudgetName(c Component) string { return Base(c) + "-budget" }

// Base is the name of a component's objects: the component and its content, so two contents
// of one component never share an object, and a reused root keeps its objects.
func Base(c Component) string { return c.Name + "-" + c.Digest()[:8] }

func meta(p Params, name string) map[string]any {
	return map[string]any{"namespace": p.Namespace, "name": name}
}

func budget(p Params, c Component, base string) map[string]any {
	return map[string]any{
		"apiVersion": "policy/v1", "kind": "PodDisruptionBudget", "metadata": meta(p, BudgetName(c)),
		"spec": map[string]any{
			"maxUnavailable": int64(1),
			"selector":       map[string]any{"matchLabels": map[string]any{"app": base}},
		},
	}
}

func service(p Params, _ Component, base string) map[string]any {
	return map[string]any{
		"apiVersion": "v1", "kind": "Service", "metadata": meta(p, base),
		"spec": map[string]any{
			"selector": map[string]any{"app": base},
			"ports":    []any{map[string]any{"name": "http", "port": int64(80), "targetPort": int64(8080)}},
		},
	}
}

// deployment omits spec.replicas: the ScaledObject sets them (§6.2).
func deployment(p Params, c Component, base string) map[string]any {
	port := int64(8080)
	if c.Invalid {
		port = 70000
	}
	return map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment", "metadata": meta(p, base),
		"spec": map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"app": base}},
			"template": map[string]any{
				"metadata": map[string]any{
					"labels":      map[string]any{"app": base},
					"annotations": map[string]any{"releaseprop.runtime.getloopscale.com/template": c.Template},
				},
				"spec": map[string]any{
					"terminationGracePeriodSeconds": int64(0),
					"containers": []any{map[string]any{
						"name": "app", "image": p.Image, "imagePullPolicy": "Never",
						"args":      []any{"-listen=0.0.0.0:8080"},
						"ports":     []any{map[string]any{"name": "http", "containerPort": port}},
						"resources": map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "16Mi"}},
					}},
				},
			},
		},
	}
}

// neverOpen is a cron window, from 00:00 to 00:05 UTC on January 1, that no sequence runs in
// (CheckOutsideTheCronWindow): an event trigger that never fires.
var neverOpen = map[string]any{"timezone": "Etc/UTC", "start": "0 0 1 1 *", "end": "5 0 1 1 *", "desiredReplicas": "2"}

// CheckOutsideTheCronWindow refuses to start a sequence that could run while neverOpen is
// open, which would scale its workloads by the clock instead of by its seed. A sequence
// lasts minutes, so it refuses from an hour before the window to its end.
func CheckOutsideTheCronWindow(now time.Time) error {
	now = now.UTC()
	window := time.Date(now.Year(), time.January, 1, 0, 0, 0, 0, time.UTC)
	if now.Month() == time.December && now.Day() == 31 {
		window = window.AddDate(1, 0, 0)
	}
	if !now.Before(window.Add(-time.Hour)) && now.Before(window.Add(5*time.Minute)) {
		return fmt.Errorf("releaseprop: %s is within an hour of the cron window of the event trigger (%s to %s UTC); run the sequences after it", now.Format(time.RFC3339), window.Format(time.RFC3339), window.Add(5*time.Minute).Format("15:04"))
	}
	return nil
}

func scaledObject(p Params, c Component, base string) map[string]any {
	minReplicas, maxReplicas := int64(1), int64(1)
	triggers := []any{map[string]any{"type": "cron", "metadata": neverOpen}}
	switch c.Scale {
	case ScaleFixedTwo:
		minReplicas, maxReplicas = 2, 2
	case ScaleCPU:
		minReplicas, maxReplicas = 1, 2
		triggers = []any{map[string]any{"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "50"}}}
	case ScaleEvent:
		minReplicas, maxReplicas = 0, 2
	}
	return map[string]any{
		"apiVersion": scalebounds.ScaledObjectGVK.GroupVersion().String(), "kind": scalebounds.ScaledObjectGVK.Kind,
		"metadata": meta(p, scalebounds.ScaledObjectName(base)),
		"spec": map[string]any{
			"scaleTargetRef":  map[string]any{"name": base},
			"minReplicaCount": minReplicas, "maxReplicaCount": maxReplicas,
			"pollingInterval": int64(5), "cooldownPeriod": int64(5),
			"triggers": triggers,
		},
	}
}

// Objects are the manifests of a component's root, in the snapshot's order: by apiVersion,
// kind and name.
func Objects(p Params, c Component) []*unstructured.Unstructured {
	base := Base(c)
	out := make([]*unstructured.Unstructured, 0, len(producers))
	for _, pr := range producers {
		out = append(out, &unstructured.Unstructured{Object: pr.make(p, c, base)})
	}
	slices.SortFunc(out, func(a, b *unstructured.Unstructured) int { return strings.Compare(objectKey(a), objectKey(b)) })
	return out
}

func objectKey(o *unstructured.Unstructured) string {
	return strings.Join([]string{o.GetAPIVersion(), o.GetKind(), o.GetName()}, "\x00")
}

// Snapshot is the release's snapshot v1, as the API's delivery outbox would hold it: one root
// of unit component per component, named after it, holding the component's objects. It is
// checked by the cell's own parser.
func Snapshot(p Params, r Release) ([]byte, error) {
	s := celldelivery.Snapshot{SchemaVersion: celldelivery.SnapshotSchemaVersion, Objects: []celldelivery.SnapshotObject{}}
	for _, c := range r.Components {
		s.Roots = append(s.Roots, celldelivery.SnapshotRoot{Name: c.Name, Unit: loopruntimev1.OwnershipUnitComponent, Content: c.Digest(), RefersTo: []string{}})
		for _, o := range Objects(p, c) {
			s.Objects = append(s.Objects, celldelivery.SnapshotObject{Root: c.Name, Manifest: o.Object})
		}
	}
	slices.SortFunc(s.Roots, func(a, b celldelivery.SnapshotRoot) int { return strings.Compare(a.Name, b.Name) })
	slices.SortStableFunc(s.Objects, func(a, b celldelivery.SnapshotObject) int { return strings.Compare(a.Root, b.Root) })
	raw, err := celldelivery.EncodeSnapshot(s)
	if err != nil {
		return nil, err
	}
	if _, err := celldelivery.ParseSnapshot(raw); err != nil {
		return nil, fmt.Errorf("the snapshot of %s: %w", r, err)
	}
	return raw, nil
}
