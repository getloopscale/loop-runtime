// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellapi

// What the API renders into an environment's snapshot and the cell reads back, for the scale,
// the pause and the resume of a workload (slice 3 of the operator plan). The renderer
// (api/internal/manifests) and the cell operator (operators/internal) are in different
// modules; both take these names from here so they cannot drift apart.
const (
	// PausedReplicasAnnotation, at "0" on a workload's canonical ScaledObject, is the pause:
	// KEDA deletes the HPA it derived and holds the Deployment at that count (KEDA 2.21.2).
	// A revision without it on the same ScaledObject is the resume.
	PausedReplicasAnnotation = "autoscaling.keda.sh/paused-replicas"
	// PausedReplicas is the only value the renderer writes into PausedReplicasAnnotation.
	PausedReplicas = "0"
	// PausedServiceName is the ExternalName Service of an environment's namespace that leads
	// to the paused responder. The cell keeps it in every delivery namespace, outside the
	// roots, as it keeps InterceptorServiceName; a snapshot holds neither, and its routes name
	// them as they are, so a pause only moves routes and creates no object.
	PausedServiceName = "paused"
	// PausedExternalName is the external name of PausedServiceName: the paused responder's
	// Service (chart loop-runtime-admission-policies, templates/cell-paused-responder.yaml).
	// The cell's admission refuses any other (templates/vap-cell-delivery.yaml).
	PausedExternalName = "loop-runtime-paused.loop-runtime-system.svc.cluster.local"
	// PausedServicePort is the port of the paused responder's Service.
	PausedServicePort = 8080
	// InterceptorServiceName is the ExternalName Service of an environment's namespace that
	// leads to the KEDA HTTP add-on's interceptor, for the route of an app at zero.
	InterceptorServiceName = "interceptor"
	// InterceptorExternalName is the external name of InterceptorServiceName.
	InterceptorExternalName = "keda-add-ons-http-interceptor-proxy.keda.svc.cluster.local"
)

// The names a paused environment's snapshot and its status carry, read by the renderer, the
// cell operator and the API's decision on a revision.
const (
	// DirectReasonPaused is the SnapshotRoot.DirectReason of a server's workload rendered
	// direct because the environment is paused: the snapshot holds no canary unit for it.
	DirectReasonPaused = "paused"
	// ComponentStatePaused is the state a component reports once the cell certified its
	// pause: zero replicas held by the paused ScaledObject, no live pod, and every route of
	// the component on PausedServiceName.
	ComponentStatePaused = "Paused"
	// ComponentReasonPaused is the reason that goes with ComponentStatePaused.
	ComponentReasonPaused = "Paused"
	// ReadyReasonAllComponentsCertified is the reason of a release's Ready condition when
	// every component is Ready or Paused and at least one is Paused.
	ReadyReasonAllComponentsCertified = "AllComponentsCertified"
)
