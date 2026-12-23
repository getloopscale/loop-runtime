// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package health_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// Each rule of Evaluate, removed, makes its own case of TestReadinessByComponentRole fail.
func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
		{Name: "a workload of another UID is the component", Edits: []mutationtest.Edit{{File: "health.go", From: "if dep.UID != exp.DeploymentUID {", To: "if false {"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/a_Deployment_of_the_same_name_the_operator_did_not_create"},
		{Name: "an observation that moved is decided on", Edits: []mutationtest.Edit{{File: "health.go", From: "if !obs.Stable {", To: "if false {"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/the_scale_changed_while_the_Deployment_was_read"},
		{Name: "a generation not observed is ready", Edits: []mutationtest.Edit{{File: "health.go", From: "if dep.Status.ObservedGeneration < dep.Generation {", To: "if false {"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/a_generation_the_controller_has_not_observed"},
		{Name: "a template not applied is ready", Edits: []mutationtest.Edit{{File: "health.go", From: "if !obs.Evidence.TemplateApplied {", To: "if false {"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/a_template_the_operator_did_not_apply"},
		{Name: "a rollout past its deadline is progressing", Edits: []mutationtest.Edit{{File: "health.go", From: "} else if stalled {", To: "} else if stalled && false {"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/a_rollout_past_its_progress_deadline"},
		{Name: "zero replicas is ready", Edits: []mutationtest.Edit{{File: "health.go", From: "if desired == 0 {", To: "if false {"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/zero_replicas"},
		{Name: "replicas not updated are ready", Edits: []mutationtest.Edit{{File: "health.go", From: "case st.UpdatedReplicas < desired:", To: "case false:"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/a_scale_raised_past_the_updated_replicas"},
		{Name: "old replicas are ready", Edits: []mutationtest.Edit{{File: "health.go", From: "case st.Replicas > st.UpdatedReplicas:", To: "case false:"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/the_previous_version_still_ready"},
		{Name: "replicas not ready are ready", Edits: []mutationtest.Edit{{File: "health.go", From: "case st.ReadyReplicas < desired:", To: "case false:"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/replicas_not_ready"},
		{Name: "replicas not available are ready", Edits: []mutationtest.Edit{{File: "health.go", From: "case st.AvailableReplicas < desired:", To: "case false:"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/replicas_not_available"},
		{Name: "any ReplicaSet is the current one", Edits: []mutationtest.Edit{{File: "health.go", From: "if controlledBy(rs.OwnerReferences, dep.UID) && rs.Annotations[revisionAnnotation] == rev {", To: "if controlledBy(rs.OwnerReferences, dep.UID) {"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/no_ReplicaSet_at_the_Deployment's_revision"},
		{Name: "a ReplicaSet of another Deployment is current", Edits: []mutationtest.Edit{{File: "health.go", From: "if controlledBy(rs.OwnerReferences, dep.UID) && rs.Annotations[revisionAnnotation] == rev {", To: "if rs.Annotations[revisionAnnotation] == rev {"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/a_ReplicaSet_at_the_revision_controlled_by_another_Deployment"},
		{Name: "the status counts are trusted for the pods", Edits: []mutationtest.Edit{{File: "health.go", From: "if int32(len(ready)) < desired {", To: "if false {"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/a_status_counting_a_pod_that_is_not_ready"},
		{Name: "a pod being deleted counts", Edits: []mutationtest.Edit{{File: "health.go", From: "if !controlledBy(p.OwnerReferences, rs.UID) || p.DeletionTimestamp != nil {", To: "if !controlledBy(p.OwnerReferences, rs.UID) {"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/a_ready_pod_being_deleted"},
		{Name: "a Service of another UID serves", Edits: []mutationtest.Edit{{File: "health.go", From: "if svc.UID != exp.ServiceUID {", To: "if false {"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/a_Service_of_the_same_name_the_operator_did_not_create"},
		{Name: "a slice of another Service counts", Edits: []mutationtest.Edit{{File: "health.go", From: "if slice.Labels[discoveryv1.LabelServiceName] != svc.Name || !controlledBy(slice.OwnerReferences, svc.UID) {", To: "if slice.Labels[discoveryv1.LabelServiceName] != svc.Name {"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/endpoints_of_a_slice_another_Service_owns"},
		{Name: "an endpoint of an old pod serves", Edits: []mutationtest.Edit{{File: "health.go", From: "if ep.TargetRef == nil || ep.TargetRef.Kind != \"Pod\" || !slices.Contains(ready, ep.TargetRef.UID) {", To: "if ep.TargetRef == nil {"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/a_Service_routing_to_a_pod_of_the_previous_version"},
		{Name: "an endpoint not ready serves", Edits: []mutationtest.Edit{{File: "health.go", From: "if ep.Conditions.Ready == nil || !*ep.Conditions.Ready {", To: "if ep.Conditions.Ready == nil {"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/a_Service_with_an_endpoint_not_ready"},
		{Name: "a route not proven is ready", Edits: []mutationtest.Edit{{File: "health.go", From: "if !obs.Evidence.RouteProven {", To: "if false {"}},
			CaughtBy: []string{"TestReadinessByComponentRole"}, Cause: "TestReadinessByComponentRole/a_route_not_proven_for_the_revision"},
		{Name: "a result of another revision certifies", Edits: []mutationtest.Edit{{File: "health.go", From: "return r.Status == StatusReady && r.Revision == revision", To: "return r.Status == StatusReady"}},
			CaughtBy: []string{"TestReadinessIsOfOneRevision"}},
		{Name: "a revision with no component is certified", Edits: []mutationtest.Edit{{File: "health.go", From: "if len(results) == 0 {\n\t\treturn false", To: "if len(results) == 0 {\n\t\treturn true"}},
			CaughtBy: []string{"TestRevisionNeedsEveryComponent"}},
		{Name: "the dry run's answer is not read", Edits: []mutationtest.Edit{{File: "reader.go", From: "return probe.GetUID() == live.UID && probe.GetGeneration() == live.Generation, nil", To: "return probe.GetUID() == live.UID, nil"}},
			CaughtBy: []string{"TestReaderAsksTheAPIServerWhetherTheTemplateIsTheApplied"}},
		{Name: "the Deployment is read once", Edits: []mutationtest.Edit{{File: "reader.go", From: "obs.Stable = last.UID == first.UID && last.ResourceVersion == first.ResourceVersion", To: "obs.Stable = last.UID == first.UID"}},
			CaughtBy: []string{"TestReaderMarksAnObservationTheScaleMovedUnder"}},
		{Name: "a field another manager took is the applied one", Edits: []mutationtest.Edit{{File: "reader.go", From: "case apierrors.IsConflict(err):\n\t\treturn false, nil", To: "case apierrors.IsConflict(err):\n\t\treturn true, nil"}},
			CaughtBy: []string{"TestReaderAsksTheAPIServerWhetherTheTemplateIsTheApplied"}},
	})
}
