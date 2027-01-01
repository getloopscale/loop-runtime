// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// Each guard of the snapshot format and of an object's root, removed, must fail the test
// that names it, for the cause it names.
func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
		{Name: "an IngressRoute with an empty list of entry points is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if !ok || !isList || len(list) == 0 {", To: "if !ok || !isList {"}},
			CaughtBy: []string{"TestSnapshotWithAnIngressRouteOffTheCellsEntryPointsIsRefused"}, Cause: "entryPoints_empty"},
		{Name: "an IngressRoute on an unknown entry point is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if !isName || !cellapi.IsIngressEntryPoint(name) {", To: "if !isName || name == \"\" {"}},
			CaughtBy: []string{"TestSnapshotWithAnIngressRouteOffTheCellsEntryPointsIsRefused"}, Cause: "an_unknown_entry_point"},
		{Name: "a snapshot of another schema version is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if *head.SchemaVersion != SnapshotSchemaVersion {", To: "if *head.SchemaVersion != SnapshotSchemaVersion && false {"}},
			CaughtBy: []string{"TestSnapshotOfAnotherSchemaVersionIsRefused"}, Cause: "want ErrSnapshotVersion"},
		{Name: "a snapshot with no version is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if head.SchemaVersion == nil {\n\t\treturn Snapshot{}, fmt.Errorf(\"%w: no schemaVersion\", ErrSnapshotVersion)\n\t}", To: "if head.SchemaVersion == nil {\n\t\thead.SchemaVersion = new(int)\n\t\t*head.SchemaVersion = SnapshotSchemaVersion\n\t}"}},
			CaughtBy: []string{"TestSnapshotOfAnotherSchemaVersionIsRefused"}, Cause: "no version"},
		{Name: "a snapshot in other bytes is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if !bytes.Equal(canonical, raw) {", To: "if !bytes.Equal(canonical, raw) && false {"}},
			CaughtBy: []string{"TestSnapshotNotCanonicallyEncodedIsRefused"}, Cause: "want ErrSnapshotNotCanonical"},
		{Name: "a cycle of references is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: `if cycle := referenceCycle(known); cycle != "" {`, To: `if cycle := referenceCycle(known); cycle != "" && false {`}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "want ErrSnapshotInvalid for a cycle"},
		{Name: "a manifest with owner references is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: `if _, ok, _ := unstructured.NestedFieldNoCopy(o.Manifest, "metadata", "ownerReferences"); ok {`, To: `if len(u.GetOwnerReferences()) > 0 {`}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "object_with_owner_references_that_do_not_convert"},
		{Name: "a Service that publishes pods that are not ready is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: `u.GetKind() == "Service" && publish {`, To: `u.GetKind() == "Service" && publish && false {`}},
			CaughtBy: []string{"TestASnapshotWhoseServicePublishesPodsThatAreNotReadyIsRefused"}, Cause: "want it refused"},
		{Name: "an object of an unknown root is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if _, ok := known[o.Root]; !ok {", To: "if _, ok := known[o.Root]; !ok && false {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "object_of_an_unknown_root"},
		{Name: "a snapshot has no size bound", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if len(raw) > MaxCanonicalSnapshotBytes {", To: "if len(raw) > MaxCanonicalSnapshotBytes && false {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "for the size"},
		{Name: "a root's deletion does not wait for its objects", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "Controller: &yes, BlockOwnerDeletion: &yes,", To: "Controller: &yes,"}},
			CaughtBy: []string{"TestObjectHangsFromItsRoot"}, Cause: "blocking its deletion"},
		{Name: "a root not created yet owns an object", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: `if root.UID == "" || root.Name == "" {`, To: `if root.Name == "" {`}},
			CaughtBy: []string{"TestObjectHangsFromItsRoot"}, Cause: "want ErrNoRoot"},
		{Name: "a manifest with the environment's labels is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "for _, key := range []string{TenantIDLabel, ProjectIDLabel, EnvironmentUIDLabel} {", To: "for _, key := range []string{} {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "object_with_the_environment_label"},
		{Name: "a number in another form is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if n, ok := nonCanonicalNumber(o.Manifest); ok {", To: "if n, ok := nonCanonicalNumber(o.Manifest); ok && false {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "negative_zero"},
		{Name: "null objects are read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if s.Objects == nil {", To: "if s.Objects == nil && false {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "objects_null"},
		{Name: "a snapshot whose roots are null is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if s.Roots == nil {", To: "if s.Roots == nil && false {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "roots_null"},
		{Name: "a root name that is not a label is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if !rootNamePattern.MatchString(r.Name) || len(r.Name) > 63 {", To: "if len(r.Name) > 63 {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "root_name_not_a_label"},
		{Name: "roots out of order or repeated are read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if i > 0 && s.Roots[i-1].Name >= r.Name {", To: "if i > 0 && false {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "root_repeated"},
		{Name: "references out of order are read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if r.RefersTo == nil || !slices.IsSorted(r.RefersTo) ||", To: "if r.RefersTo == nil ||"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "refersTo_out_of_order"},
		{Name: "a root is added beside the owners an object named", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "obj.SetOwnerReferences([]metav1.OwnerReference{{", To: "obj.SetOwnerReferences(append(obj.GetOwnerReferences(), metav1.OwnerReference{"},
			{File: "snapshot.go", From: "Controller: &yes, BlockOwnerDeletion: &yes,\n\t}})", To: "Controller: &yes, BlockOwnerDeletion: &yes,\n\t}))"}},
			CaughtBy: []string{"TestObjectHangsFromItsRoot"}, Cause: "want the root alone"},
		{Name: "an object held twice is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if first, ok := held[id]; ok {", To: "if first, ok := held[id]; ok && false {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "for an object held twice"},
		{Name: "a workload's fields are read on another unit", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if r.Unit != loopruntimev1.OwnershipUnitWorkload && workloadFields {", To: "if r.Unit != loopruntimev1.OwnershipUnitWorkload && workloadFields && false {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "role_on_a_component"},
		{Name: "steps are read on another unit", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if r.Unit != loopruntimev1.OwnershipUnitCanary && r.Steps != nil {", To: "if r.Unit != loopruntimev1.OwnershipUnitCanary && r.Steps != nil && false {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "steps_on_a_workload"},
		{Name: "a workload of any role is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if r.Role != RoleServer && r.Role != RoleWorker {", To: "if r.Role == \"\" {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "workload_of_another_role"},
		{Name: "a workload without a floor is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if r.MinReplicas == nil || *r.MinReplicas < 0 {", To: "if r.MinReplicas != nil && *r.MinReplicas < 0 {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "workload_without_a_floor"},
		{Name: "a negative floor is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if r.MinReplicas == nil || *r.MinReplicas < 0 {", To: "if r.MinReplicas == nil {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "negative_floor"},
		{Name: "a server with a floor is delivered directly to scale to zero", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if r.Role != RoleServer || *r.MinReplicas != 0 {", To: "if r.Role != RoleServer {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "scale_to_zero_with_a_floor"},
		{Name: "a server is delivered directly as a worker", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if r.Role != RoleWorker {\n\t\t\t\treturn invalid(\"workload %s: delivered directly as a worker", To: "if false {\n\t\t\t\treturn invalid(\"workload %s: delivered directly as a worker"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_server_delivered_as_a_worker"},
		{Name: "a workload at zero is progressive", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if r.Role != RoleServer || *r.MinReplicas < 1 {", To: "if r.Role != RoleServer {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "progressive_at_zero"},
		{Name: "a worker is progressive", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if r.Role != RoleServer || *r.MinReplicas < 1 {", To: "if *r.MinReplicas < 1 {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "progressive_worker"},
		{Name: "a progressive workload has a direct reason", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if r.DirectReason != \"\" {\n\t\t\treturn invalid(\"workload %s: a progressive", To: "if false {\n\t\t\treturn invalid(\"workload %s: a progressive"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "progressive_with_a_direct_reason"},
		{Name: "a progressive workload without a canary is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if _, ok := canaryOf[r.Name]; !ok {", To: "if _, ok := canaryOf[r.Name]; !ok && false {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "progressive_without_a_canary"},
		{Name: "a workload of any delivery is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "\tdefault:\n\t\treturn invalid(\"workload %s: delivery %q", To: "\tdefault:\n\t\treturn nil\n\t\treturn invalid(\"workload %s: delivery %q"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "workload_without_a_delivery"},
		{Name: "steps that do not start at 0 are read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if len(r.Steps) < 2 || r.Steps[0] != 0 || r.Steps[len(r.Steps)-1] != 100 {", To: "if len(r.Steps) < 2 || r.Steps[len(r.Steps)-1] != 100 {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "steps_that_do_not_start_at_0"},
		{Name: "steps that do not end at 100 are read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if len(r.Steps) < 2 || r.Steps[0] != 0 || r.Steps[len(r.Steps)-1] != 100 {", To: "if len(r.Steps) < 2 || r.Steps[0] != 0 {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "steps_that_do_not_end_at_100"},
		{Name: "steps that are not ascending are read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if r.Steps[i] <= r.Steps[i-1] {", To: "if r.Steps[i] < r.Steps[i-1] {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_step_repeated"},
		{Name: "a canary of another unit is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "\t\tdefault:\n\t\t\treturn \"\", invalid(\"canary %s refers to %s root", To: "\t\tdefault:\n\t\t\tcontinue\n\t\t\treturn \"\", invalid(\"canary %s refers to %s root"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "canary_of_a_component"},
		{Name: "a canary without routes is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if routes == \"\" {\n\t\treturn \"\", invalid(\"canary %s refers to no routes\"", To: "if false {\n\t\treturn \"\", invalid(\"canary %s refers to no routes\""}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "canary_without_routes"},
		{Name: "a canary of a direct workload is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if w := known[workloads[0]]; w.Delivery != DeliveryProgressive {", To: "if w := known[workloads[0]]; false {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "canary_of_a_direct_workload"},
		{Name: "two canaries promote one workload", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if other, ok := canaryOf[workload]; ok {", To: "if other, ok := canaryOf[workload]; ok && false {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "two_canaries_of_one_workload"},
		{Name: "a floor the objects do not hold is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if *r.MinReplicas != floor {", To: "if *r.MinReplicas != floor && false {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_floor_the_Deployment_does_not_hold"},
		{Name: "the floor of a ScaledObject is taken from the Deployment", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if len(scaled) == 1 {", To: "if false {"}},
			CaughtBy: []string{"TestWorkloadFloorIsTheScaledObjects"}, AnyCause: []string{"a floor of 3 under a ScaledObject", "has neither replicas nor a ScaledObject"}},
		{Name: "a direct workload without a reason is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "\t\tcase DirectEnvironment:\n", To: "\t\tcase DirectEnvironment, \"\":\n"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "direct_without_a_reason"},
		{Name: "a workload that would have no canary is delivered because of the cell", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if r.Role != RoleServer || *r.MinReplicas == 0 {", To: "if false {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_worker_delivered_because_of_the_cell"},
		{Name: "an apply without replicas drops the ones the root was created with", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "!declared && live.Spec.Replicas != nil {", To: "!declared && false {"}},
			CaughtBy: []string{"TestAnApplyWithoutReplicasKeepsTheOnesTheRootWasCreatedWith"}, Cause: "want 0 (true)"},
		{Name: "the operator's own CREATE is taken for the autoscaler", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "e.Operation == metav1.ManagedFieldsOperationUpdate && !barrier.AttemptManager(e.Manager) && ownsReplicas(e)", To: "e.Operation == metav1.ManagedFieldsOperationUpdate && (e.Manager == \"\" || !barrier.AttemptManager(\"\")) && ownsReplicas(e)"}},
			CaughtBy: []string{"TestAnApplyWithoutReplicasKeepsTheOnesTheRootWasCreatedWith"}, Cause: "created_paused_by_the_operator"},
		{Name: "a snapshot holds a platform Service", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "\t\tcase key.kind == kindService && PlatformService(key.name):\n", To: "\t\tcase false:\n"}},
			CaughtBy: []string{"TestASnapshotThatHoldsAPlatformServiceIsRefused"}, Cause: "want it refused as a platform Service"},
		{Name: "a Deployment the revision does not scale takes its replicas back from the HPA", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "\tif scaledByAnother(live) {\n\t\tunstructured.RemoveNestedField", To: "\tif scaled[root] == obj.GetName() && scaledByAnother(live) {\n\t\tunstructured.RemoveNestedField"}},
			CaughtBy: []string{"TestTheReplicasOfAnAutoscaledDeploymentGoToTheWriterThatScaledIt"}, Cause: "a_Deployment_without_ScaledObject_the_HPA_scaled"},
		{Name: "a revision pauses part of the environment", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if paused != \"\" && running != \"\" {", To: "if false {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_paused_workload_beside_one_that_runs"},
		{Name: "a workload's pause is not checked against its ScaledObject", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if b.Paused != (r.DirectReason == DirectPaused) {", To: "if false {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_paused_workload_whose_ScaledObject_runs"},
		{Name: "a paused workload's floor is read as the paused count", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "\t\t\tif b.Paused {\n\t\t\t\tresumed := so.DeepCopy()", To: "\t\t\tif false {\n\t\t\t\tresumed := so.DeepCopy()"}},
			CaughtBy: []string{"TestAPausedEnvironmentDeliversEveryWorkloadDirectly"}, Cause: "declares a floor of 2, its objects hold 0"},
		{Name: "a paused workload needs no ScaledObject", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "\t\t\tif r.DirectReason == DirectPaused {\n\t\t\t\treturn invalid(\"workload %s is delivered as paused and no ScaledObject", To: "\t\t\tif false {\n\t\t\t\treturn invalid(\"workload %s is delivered as paused and no ScaledObject"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_paused_workload_with_no_ScaledObject"},
		{Name: "a paused environment is not read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "\t\tcase DirectPaused:\n", To: "\t\tcase \"\":\n"}},
			CaughtBy: []string{"TestAPausedEnvironmentDeliversEveryWorkloadDirectly"}, Cause: "a paused environment"},
		{Name: "a cell both runs canaries and runs none", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if cellLevel != \"\" && len(canaryOf) > 0 {", To: "if cellLevel != \"\" && len(canaryOf) > 0 && false {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_cell_that_runs_no_canary_beside_a_canary"},
		{Name: "a canary requires no level above the direct delivery", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "\t\tif r.Unit == loopruntimev1.OwnershipUnitCanary {\n\t\t\treturn CanaryOperatorLevel, nil", To: "\t\tif r.Unit == \"\" {\n\t\t\treturn CanaryOperatorLevel, nil"}},
			CaughtBy: []string{"TestTheLevelASnapshotRequires"}, Cause: "requires level 1"},
		{Name: "an environment both runs canaries and runs none", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if environment != \"\" && other != \"\" {", To: "if environment != \"\" && other != \"\" && false {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "no_canary_beside_canaries"},
		{Name: "a canary that weighs part of its routes is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if !slices.Equal(r.RefersTo, want) {", To: "if !slices.Equal(r.RefersTo, want) && false {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_canary_that_leaves_a_domain_out"},
		{Name: "a canary weighs the domains of other routes", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if root.Unit == loopruntimev1.OwnershipUnitDomain && slices.Contains(root.RefersTo, routes) {", To: "if root.Unit == loopruntimev1.OwnershipUnitDomain {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_canary_of_a_domain_of_other_routes"},
		{Name: "a workload of any number of Deployments and ScaledObjects is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if len(deployments) != 1 || len(scaled) > 1 {", To: "if len(deployments) == 0 {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_workload_of_two_Deployments"},
		{Name: "a ScaledObject of another Deployment is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if target != deployment.GetName() || (kind != \"\" && kind != \"Deployment\") || (apiVersion", To: "if (kind != \"\" && kind != \"Deployment\") || (apiVersion"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_ScaledObject_of_another_Deployment"},
		{Name: "routes of any number of workloads are read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if len(r.RefersTo) != 1 || known[r.RefersTo[0]].Unit != loopruntimev1.OwnershipUnitWorkload {", To: "if false {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "routes_of_no_workload"},
		{Name: "a domain of any routes is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if len(r.RefersTo) != 1 || known[r.RefersTo[0]].Unit != loopruntimev1.OwnershipUnitRoutes {", To: "if false {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_domain_of_no_routes"},
		{Name: "a canary that leaves a route unweighed is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if len(stable) == 0 || !slices.Equal(stable, weighted) {", To: "if len(stable) == 0 {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_canary_that_leaves_a_domain's_route_unweighed"},
		{Name: "a weighted route to any backend is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if len(svc) != 2 || svc[\"kind\"] != \"TraefikService\" || svc[\"name\"] != c.Name {", To: "if svc[\"name\"] != c.Name {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_weighted_route_to_a_Service"},
		{Name: "weighted routes to two TraefikServices are read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "|| svc[\"name\"] != c.Name {", To: "|| svc[\"name\"] == \"\" {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "weighted_routes_to_two_TraefikServices"},
		{Name: "a canary holds any kind", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "\t\t\tcase o.Root == c.Name:\n\t\t\t\treturn invalid(", To: "\t\t\tcase o.Root == c.Name:\n\t\t\t\tcontinue\n\t\t\t\treturn invalid("}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_canary_that_holds_a_Service"},
		{Name: "a ScaledObject of another API is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: " || (apiVersion != \"\" && apiVersion != \"apps/v1\") {", To: " {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_ScaledObject_of_another_API"},
		{Name: "a ScaledObject of any name is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if want := scalebounds.ScaledObjectName(deployment.GetName()); so.GetName() != want {", To: "if want := scalebounds.ScaledObjectName(deployment.GetName()); false {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_ScaledObject_of_another_name"},
		{Name: "a canary reads routes of no workload", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "\tif len(workloads) != 1 {\n\t\treturn \"\", invalid(\"canary %s weighs the routes", To: "\tif false {\n\t\treturn \"\", invalid(\"canary %s weighs the routes"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "routes_of_no_workload_before_their_canary"},
		{Name: "two routes of one workload are read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if other, taken := routesOf[r.RefersTo[0]]; taken {", To: "if other, taken := routesOf[r.RefersTo[0]]; taken && false {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_second_routes_of_a_canary's_workload"},
		{Name: "a weighted route of any priority is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if weightedLow <= stableTop {", To: "if weightedLow < stableTop {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_weighted_route_behind_the_stable_one"},
		{Name: "only the rules of a weighted route are compared", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "\t\tspec[\"routes\"] = bares\n", To: "\t\tspec = map[string]any{\"routes\": bares}\n"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_weighted_route_on_fewer_entry_points"},
		{Name: "a canary of no rules is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if len(routes) == 0 {\n\t\t\t\t\treturn invalid(\"canary %s: IngressRoute %s weighs no route\"", To: "if false {\n\t\t\t\t\treturn invalid(\"canary %s: IngressRoute %s weighs no route\""}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "routes_without_rules"},
		{Name: "a canary of two AnalysisTemplates is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if templates++; templates > 1 {", To: "if templates++; templates > 2 {"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "two_AnalysisTemplates"},
		{Name: "a ScaledObject target of any type is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "\t\t\t\tif err != nil {\n\t\t\t\t\treturn invalid(\"workload %s: ScaledObject %s: scaleTargetRef", To: "\t\t\t\tif false {\n\t\t\t\t\treturn invalid(\"workload %s: ScaledObject %s: scaleTargetRef"}},
			CaughtBy: []string{"TestSnapshotUnitFieldsAreChecked"}, Cause: "a_ScaledObject_target_that_is_not_a_string"},
		{Name: "a kind its unit does not hold is applied", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "\t\tcase !held:\n", To: "\t\tcase !held && false:\n"}},
			CaughtBy: []string{"TestRewriteRefusesWhatItCannotName"}, Cause: "a_kind_the_unit_does_not_hold"},
		{Name: "an instance name above a DNS label is applied", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "if limit := maxName(key.kind); len(name) > limit {", To: "if limit := maxName(key.kind); false && len(name) > limit {"}},
			CaughtBy: []string{"TestRewriteRefusesWhatItCannotName"}, Cause: "a_ScaledObject_whose_instance_name_is_not_a_DNS_label"},
		{Name: "a pinned secret keeps its base name", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "\t\tkindExternalSecret: true, kindMiddleware: true},", To: "\t\tkindExternalSecret: false, kindMiddleware: true},"}},
			CaughtBy: []string{"TestRewriteLeavesNoReferenceToABaseName"}, Cause: "of root shop-api-workload is named shop-api-secrets-"},
		{Name: "a pinned secret named after no Deployment of its workload is applied", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "|| !strings.HasPrefix(key.name, other.name+pinnedSecretInfix) {", To: "|| !strings.HasPrefix(key.name, other.name+pinnedSecretInfix) && false {"}},
			CaughtBy: []string{"TestRewriteRefusesWhatItCannotName"}, Cause: "an_ExternalSecret_not_named_after_its_workload's_Deployment"},
		{Name: "an ExternalSecret that writes a Secret of another name is applied", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "\tif target != name {\n", To: "\tif target != name && false {\n"}},
			CaughtBy: []string{"TestRewriteRefusesWhatItCannotName"}, Cause: "an_ExternalSecret_that_writes_a_Secret_of_another_name"},
		{Name: "an ExternalSecret writes the Secret under its base name", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "return unstructured.SetNestedField(m, rw.renamed[objectKey{kindExternalSecret, name}], \"spec\", \"target\", \"name\")", To: "return nil"}},
			CaughtBy: []string{"TestRewriteLeavesNoReferenceToABaseName"}, Cause: "not one of its own name"},
		{Name: "a Deployment mounts its pinned Secret by the base name", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "if !set || !held {", To: "if !set || !held || true {"}},
			CaughtBy: []string{"TestRewriteLeavesNoReferenceToABaseName"}, Cause: "which no ExternalSecret of its instance writes"},
		{Name: "a Deployment mounts the pinned Secret of another workload", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "if owner != root {", To: "if owner != root && false {"}},
			CaughtBy: []string{"TestRewriteRefusesWhatItCannotName"}, Cause: "a_Deployment_that_mounts_the_Secret_of_another_workload"},
		{Name: "a pinned secret's instance name is held to a DNS label", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "\t\treturn validation.DNS1123SubdomainMaxLength\n", To: "\t\treturn validation.DNS1123LabelMaxLength\n"}},
			CaughtBy: []string{"TestAPinnedSecretsInstanceNameIsASubdomain"}, Cause: "is longer than 63 characters"},
		{Name: "a component root's ScaledObject is named after an instance", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "key.kind != kindScaledObject || !perRoot {", To: "key.kind != kindScaledObject || !perRoot && false {"}},
			CaughtBy: []string{"TestAComponentRootKeepsItsScaledObjectsName"}, Cause: "the ScaledObject is not named api-0123abcd-scaledobject"},
		{Name: "a ScaledObject of another workload's Deployment is applied", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "if rw.owner[target] != root {", To: "if false {"}},
			CaughtBy: []string{"TestRewriteRefusesWhatItCannotName"}, Cause: "a_ScaledObject_of_a_Deployment_of_another_workload"},
		{Name: "a scaler waits on an InterceptorRoute the snapshot does not hold", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "\t\tif !held {\n\t\t\treturn invalid(\"ScaledObject %s: trigger", To: "\t\tif !held && false {\n\t\t\treturn invalid(\"ScaledObject %s: trigger"}},
			CaughtBy: []string{"TestRewriteRefusesWhatItCannotName"}, Cause: "a_scaler_that_waits_on_an_InterceptorRoute"},
		{Name: "a route through an unknown Middleware is applied", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "\tif !held {\n\t\treturn \"\", invalid(\"%s %q is not in the snapshot\", kind.Kind, base)", To: "\tif !held && kind == kindService {\n\t\treturn \"\", invalid(\"%s %q is not in the snapshot\", kind.Kind, base)"}},
			CaughtBy: []string{"TestRewriteRefusesWhatItCannotName"}, Cause: "a_route_through_a_Middleware"},
		{Name: "a route to an unknown Service is applied", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "\tif !held {\n\t\treturn \"\", invalid(\"%s %q is not in the snapshot\", kind.Kind, base)", To: "\tif !held && kind == kindMiddleware {\n\t\treturn \"\", invalid(\"%s %q is not in the snapshot\", kind.Kind, base)"}},
			CaughtBy: []string{"TestRewriteRefusesWhatItCannotName"}, Cause: "a_route_to_a_Service_the_snapshot_does_not_hold"},
		{Name: "a workload with no serving instance is routed", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "\tif !ok {\n\t\treturn \"\", invalid(\"workload %s has no serving instance\", root)", To: "\tif !ok && false {\n\t\treturn \"\", invalid(\"workload %s has no serving instance\", root)"}},
			CaughtBy: []string{"TestRewriteRefusesWhatItCannotName"}, Cause: "a_workload_with_no_serving_instance"},
		{Name: "a route to the TraefikService of no canary is applied", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "if !ok || r.Unit != loopruntimev1.OwnershipUnitCanary {", To: "if !ok || r.Unit == \"\" {"}},
			CaughtBy: []string{"TestRewriteRefusesWhatItCannotName"}, Cause: "a_route_to_a_TraefikService_of_no_canary"},
		{Name: "a root with no root of the record is applied", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "if _, ok := p.Roots[r.Name]; !ok {", To: "if _, ok := p.Roots[r.Name]; !ok && false {"}},
			CaughtBy: []string{"TestRewriteRefusesWhatItCannotName"}, Cause: "a_root_with_no_root_of_the_record"},
		{Name: "a Deployment without selector labels is applied", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "if err != nil || !ok || len(labels) == 0 {", To: "if err != nil || !ok && false || len(labels) < 0 {"}},
			CaughtBy: []string{"TestRewriteRefusesWhatItCannotName"}, Cause: "a_Deployment_without_selector_labels"},
		{Name: "a workload Service selects every instance", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "\t\t\terr = label(m, instance, \"spec\", \"selector\")\n", To: "\t\t\terr = nil\n"}},
			CaughtBy: []string{"TestRewriteLeavesNoReferenceToABaseName"}, Cause: "selects instance"},
		{Name: "a Deployment's pods are not marked", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "\t\t\tlabel(m, instance, \"spec\", \"template\", \"metadata\", \"labels\"),\n", To: "\t\t\tnil,\n"}},
			CaughtBy: []string{"TestRewriteLeavesNoReferenceToABaseName"}, Cause: "pods of instance"},
		{Name: "a route leads to the candidate's Service", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "\tserving, ok := rw.place.Serving[root]\n", To: "\tserving, ok := rw.place.Roots[root]\n"}},
			CaughtBy: []string{"TestRoutesLeadToTheServingInstance"}, Cause: "want the serving instance's Service"},
		{Name: "a Certificate is named per root", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "Domain: {kindIngressRoute: true, kindCertificate: false}", To: "Domain: {kindIngressRoute: true, kindCertificate: true}"}},
			CaughtBy: []string{"TestRewriteKeepsTheNameOfACertificateOnARoutesOrDomainRoot"}, Cause: "Certificate"},
		{Name: "a Certificate on a routes root is named per root", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "kindService: true, kindCertificate: false},", To: "kindService: true, kindCertificate: true},"}},
			CaughtBy: []string{"TestRewriteKeepsTheNameOfACertificateOnARoutesOrDomainRoot"}, Cause: "Certificate"},
		{Name: "a Middleware reference keeps its base name", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "\t\t\tref[\"name\"] = renamed\n", To: "\t\t\t_ = renamed\n"}},
			CaughtBy: []string{"TestRewriteLeavesNoReferenceToABaseName"}, Cause: "uses Middleware"},
		{Name: "a ScaledObject keeps scaling the base Deployment", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "if err := unstructured.SetNestedField(m, rw.renamed[objectKey{kindDeployment, target}], \"spec\", \"scaleTargetRef\", \"name\"); err != nil {", To: "if err := unstructured.SetNestedField(m, target, \"spec\", \"scaleTargetRef\", \"name\"); err != nil {"}},
			CaughtBy: []string{"TestRewriteLeavesNoReferenceToABaseName"}, Cause: "not the canonical one"},
		{Name: "an InterceptorRoute keeps the base Service", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "err = rw.reference(m, func(name string) (string, error) { return rw.service(name) }, \"spec\", \"target\", \"service\")", To: "err = nil"}},
			CaughtBy: []string{"TestRewriteLeavesNoReferenceToABaseName"}, Cause: "InterceptorRoute"},
		{Name: "the revision Middleware says no revision", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "return unstructured.SetNestedField(m, strconv.FormatInt(revision, 10), \"spec\", \"headers\", \"customResponseHeaders\", RevisionHeader)", To: "return unstructured.SetNestedField(m, strconv.FormatInt(revision, 10)[:0], \"spec\", \"headers\", \"customResponseHeaders\", RevisionHeader)"}},
			CaughtBy: []string{"TestTheRevisionHeaderNamesTheServingInstance"}, Cause: `want "3"`},
		{Name: "a route uses the revision Middleware of its own revision's instance", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "\treturn rw.routed(kindMiddleware, base)\n}", To: "\treturn rw.renamed[objectKey{kindMiddleware, base}], nil\n}"}},
			CaughtBy: []string{"TestTheRevisionHeaderNamesTheServingInstance"}, Cause: "through"},
		{Name: "a route names the revision Middleware of a serving instance that has none", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "\t\trw.place.Unrevisioned[rw.place.Serving[root]] {", To: "\t\trw.place.Unrevisioned[rw.place.Serving[root]] && false {"}},
			CaughtBy: []string{"TestARouteToAnInstanceWithoutRevisionMiddlewareGoesWithoutIt"}, Cause: "which the pass does not write"},
		{Name: "a workload holds any Middleware", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "if len(spec) != 1 || len(headers) != 1 || len(values) != 1 || !isString || value != \"\" {", To: "if false && (len(spec) != 1 || len(headers) != 1 || len(values) != 1 || !isString || value != \"\") {"}},
			CaughtBy: []string{"TestAWorkloadMiddlewareIsOnlyTheRevisionOne"}, Cause: "want ErrSnapshotInvalid"},
		{Name: "an instance of no known revision says revision 0", Edits: []mutationtest.Edit{
			{File: "instances.go", From: "\tif revision <= 0 {\n", To: "\tif revision < 0 {\n"}},
			CaughtBy: []string{"TestAWorkloadMiddlewareIsOnlyTheRevisionOne"}, Cause: "an_instance_of_no_known_revision"},
		{Name: "a weighted route carries the revision header", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "spec, routes, err := shape(o.Manifest, false)", To: "spec, routes, err := shape(o.Manifest, true)"}},
			CaughtBy: []string{"TestAWeightedRouteCarriesNoRevisionHeader"}, Cause: "want ErrSnapshotInvalid"},
		{Name: "a twin is derived for an instance that already serves", Edits: []mutationtest.Edit{
			{File: "preview.go", From: "\treturn p.Serving[w.Name] != p.Roots[w.Name]\n", To: "\treturn true\n"}},
			CaughtBy: []string{"TestAServingInstanceGetsNoTwin"}, Cause: "want none"},
		{Name: "a server that scales to zero gets a twin", Edits: []mutationtest.Edit{
			{File: "preview.go", From: "\tif w.MinReplicas == nil || *w.MinReplicas < 1 {\n\t\treturn false\n\t}\n", To: ""}},
			CaughtBy: []string{"TestOnlyADirectServerWithAFloorGetsATwin"}, Cause: "direct-scale-to-zero"},
		{Name: "a progressive server gets a twin", Edits: []mutationtest.Edit{
			{File: "preview.go", From: "w.Role != RoleServer || w.Delivery != DeliveryDirect {", To: "w.Role != RoleServer {"}},
			CaughtBy: []string{"TestOnlyADirectServerWithAFloorGetsATwin"}, Cause: "canary-manual"},
		{Name: "the domain unit's routes get no twin", Edits: []mutationtest.Edit{
			{File: "preview.go", From: "\t\t\tif w, ok := leadsTo[r.RefersTo[0]]; ok {\n\t\t\t\tleadsTo[r.Name] = w\n\t\t\t}\n", To: ""}},
			CaughtBy: []string{"TestACandidateServerGetsATwinOfEachStableRoute"}, Cause: "want one for each"},
		{Name: "a twin leads to the serving instance", Edits: []mutationtest.Edit{
			{File: "preview.go", From: "Serving: with(p.Serving, w.Name, p.Roots[w.Name])", To: "Serving: p.Serving"}},
			CaughtBy: []string{"TestACandidateServerGetsATwinOfEachStableRoute"}, Cause: "want the candidate's"},
		{Name: "a twin hangs from its routes root", Edits: []mutationtest.Edit{
			{File: "preview.go", From: "out = append(out, SnapshotObject{Root: w.Name, Manifest: twin})", To: "out = append(out, SnapshotObject{Root: o.Root, Manifest: twin})"}},
			CaughtBy: []string{"TestACandidateServerGetsATwinOfEachStableRoute"}, Cause: "want the workload's"},
		{Name: "a twin keeps the public entry points", Edits: []mutationtest.Edit{
			{File: "preview.go", From: "\tif err := unstructured.SetNestedStringSlice(twin, []string{PreviewEntryPoint}, \"spec\", \"entryPoints\"); err != nil {", To: "\tif err := unstructured.SetNestedStringSlice(twin, eps, \"spec\", \"entryPoints\"); err != nil {"}},
			CaughtBy: []string{"TestACandidateServerGetsATwinOfEachStableRoute"}, Cause: "is on entry points"},
		{Name: "a twin matches no instance header", Edits: []mutationtest.Edit{
			{File: "preview.go", From: "\t\troute[\"match\"] = \"Host(`\" + host + \"`) && Header(`\" + InstanceHeader + \"`, `\" + id + \"`)\"\n", To: "\t\troute[\"match\"] = \"Host(`\" + host + \"`)\"\n"}},
			CaughtBy: []string{"TestACandidateServerGetsATwinOfEachStableRoute"}, Cause: "with the candidate's instance header"},
		{Name: "a twin keeps the stable route's TLS option", Edits: []mutationtest.Edit{
			{File: "preview.go", From: "map[string]any{\"name\": opts.TLSOption, \"namespace\": opts.RouterNamespace}, \"spec\", \"tls\", \"options\")", To: "map[string]any{}, \"spec\", \"tls\", \"x\")"}},
			CaughtBy: []string{"TestACandidateServerGetsATwinOfEachStableRoute"}, Cause: "want traefik/preview"},
		{Name: "a stable route on any entry point is twinned", Edits: []mutationtest.Edit{
			{File: "preview.go", From: "\tif len(eps) == 0 || slices.ContainsFunc(eps, func(ep string) bool { return !cellapi.IsIngressEntryPoint(ep) }) {", To: "\tif false && (len(eps) == 0 || slices.ContainsFunc(eps, func(ep string) bool { return !cellapi.IsIngressEntryPoint(ep) })) {"}},
			CaughtBy: []string{"TestAStableRouteTheTwinCannotFollowIsRefused"}, Cause: "on preview"},
		{Name: "a match of more than one host is twinned", Edits: []mutationtest.Edit{
			{File: "preview.go", From: "\t\tif c == '`' || c == '(' || c == ')' || c == ' ' || c == '&' || c == '|' {", To: "\t\tif c == 0 {"}},
			CaughtBy: []string{"TestAStableRouteTheTwinCannotFollowIsRefused"}, Cause: "matching two hosts"},
		{Name: "a twin needs no router settings", Edits: []mutationtest.Edit{
			{File: "preview.go", From: "\tif opts.RouterNamespace == \"\" || opts.TLSOption == \"\" {", To: "\tif opts.RouterNamespace == \"\" && opts.TLSOption == \"\" {"}},
			CaughtBy: []string{"TestATwinNeedsTheRoutersSettings"}, Cause: "want one"},
		{Name: "a twin's name is not bounded", Edits: []mutationtest.Edit{
			{File: "preview.go", From: "\tif len(name) <= validation.DNS1123LabelMaxLength {", To: "\tif true {"}},
			CaughtBy: []string{"TestPreviewRouteNameIsABoundedLabel"}, Cause: "want at most 63"},
		{Name: "two long names share a twin name", Edits: []mutationtest.Edit{
			{File: "preview.go", From: "\tsum := sha256.Sum256([]byte(stable))", To: "\tsum := sha256.Sum256([]byte(stable[:8]))"}},
			CaughtBy: []string{"TestPreviewRouteNameIsABoundedLabel"}, Cause: "share twin name"},
		{Name: "a list holding preview is taken for a twin", Edits: []mutationtest.Edit{
			{File: "preview.go", From: "\treturn len(entryPoints) == 1 && entryPoints[0] == PreviewEntryPoint", To: "\treturn slices.Contains(entryPoints, PreviewEntryPoint)"}},
			CaughtBy: []string{"TestIsPreviewIsExactlyThePreviewEntryPoint"}, Cause: "IsPreview([preview websecure])"},
	})
}
