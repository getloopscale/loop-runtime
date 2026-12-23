// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package exclusion_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls: each mutant breaks one guard of the production code and names the
// tests that must fail with it, and what they must say (see package mutationtest).
var mutants = []mutationtest.Mutant{
	{Name: "a foreign CREATE is admitted", Edits: []mutationtest.Edit{
		{File: "namespace.go", From: "case admissionv1.Create:\n\t\treturn deny(", To: "case admissionv1.Create:\n\t\treturn allow\n\t\treturn deny("}},
		CaughtBy: []string{"TestForeignObjectIsNeverTouched"},
		Cause:    "a foreign CREATE was not refused"},
	{Name: "a foreign update adds an owner", Edits: []mutationtest.Edit{
		{File: "namespace.go", From: "if barrier.AddsOwner(before, after) {", To: "if false && barrier.AddsOwner(before, after) {"}},
		CaughtBy: []string{"TestForeignUpdateThatAddsAnOwnerIsRefused"},
		Cause:    "a foreign update that adds an owner was not refused"},
	{Name: "updates are not sent to the webhook", Edits: []mutationtest.Edit{
		{File: "namespace.go", From: "Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},", To: "Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},"}},
		CaughtBy: []string{"TestForeignUpdateThatAddsAnOwnerIsRefused"},
		Cause:    "a foreign update that adds an owner was not refused"},
	{Name: "the fenced controllers are refused", Edits: []mutationtest.Edit{
		{File: "namespace.go", From: "|| slices.Contains(a.Controllers, user) {", To: "{"}},
		CaughtBy: []string{"TestFencedControllerWritesLikeTheOperator"},
		Cause:    "the fenced controller's CREATE"},
	{Name: "every update goes to the webhook", Edits: []mutationtest.Edit{
		{File: "namespace.go", From: `Expression: "request.operation == 'CREATE' || (" + barrier.AddsDependentCEL + ")",`, To: `Expression: "true",`}},
		CaughtBy: []string{"TestExclusionWebhookSelectsOnlyCreatesAndUpdatesThatAddAnOwner"},
		Cause:    "an update that adds no owner went to the webhook"},
	{Name: "anyone changes the environment label", Edits: []mutationtest.Edit{
		{File: "namespace.go", From: "if before != after || had != has {", To: "if false && (before != after || had != has) {"}},
		CaughtBy: []string{"TestForeignObjectIsNeverTouched"},
		Cause:    "removing the label was not refused"},
	{Name: "an empty environment label counts as none", Edits: []mutationtest.Edit{
		{File: "namespace.go", From: "if before != after || had != has {", To: "if before != after || false && had != has {"}},
		CaughtBy: []string{"TestEnvironmentLabelIsSetOnlyAtCreation"},
		Cause:    "with an empty value was not refused"},
	{Name: "the operator changes the environment label", Edits: []mutationtest.Edit{
		{File: "namespace.go", From: `if req.Resource.Group == "" && req.Resource.Resource == "namespaces" {`, To: `if req.Resource.Group == "" && req.Resource.Resource == "namespaces" && req.UserInfo.Username != a.Operator {`}},
		CaughtBy: []string{"TestEnvironmentLabelIsSetOnlyAtCreation"},
		Cause:    "the operator labeling an existing namespace was not refused"},
	{Name: "a fenced controller changes the environment label", Edits: []mutationtest.Edit{
		{File: "namespace.go", From: `if req.Resource.Group == "" && req.Resource.Resource == "namespaces" {`, To: `if req.Resource.Group == "" && req.Resource.Resource == "namespaces" && !slices.Contains(a.Controllers, req.UserInfo.Username) {`}},
		CaughtBy: []string{"TestEnvironmentLabelIsSetOnlyAtCreation"},
		Cause:    "a fenced controller labeling an existing namespace was not refused"},
	{Name: "the status subresource is not registered", Edits: []mutationtest.Edit{
		{File: "namespace.go", From: `Resources: []string{"namespaces", "namespaces/status", "namespaces/finalize"}`, To: `Resources: []string{"namespaces", "namespaces/finalize"}`}},
		CaughtBy: []string{"TestForeignObjectIsNeverTouched"},
		Cause:    "removing the label through the status was not refused"},
	{Name: "the end does not wait for the drain", Edits: []mutationtest.Edit{
		{File: "../barrier/absence.go", From: "if !r.Drained() {", To: "if !r.Drained() && false {"}},
		CaughtBy: []string{"TestFinishWaitsForTheDrain"},
		Cause:    "the end went ahead with a write pending"},
	{Name: "a namespace labeled for the environment is left out", Edits: []mutationtest.Edit{
		{File: "../barrier/absence.go", From: "if !slices.Contains(r.Namespaces, ns.Name) {", To: "if false {"}},
		CaughtBy: []string{"TestNamespaceNotOnRecordRefusesTheEnd"},
		Cause:    "the end left a namespace of the environment unlisted"},
	{Name: "a group that failed discovery is left out", Edits: []mutationtest.Edit{
		{File: "../barrier/absence.go", From: "if discovery.IsGroupDiscoveryFailedError(err) {\n\t\treturn nil, fmt.Errorf(\"%w: %w\", ErrIncompleteListing, err)\n\t}",
			To: "if discovery.IsGroupDiscoveryFailedError(err) {\n\t\terr = nil\n\t}"}},
		CaughtBy: []string{"TestNamespaceFinalizesOnlyAfterAFullListing"},
		Cause:    "the environment was finished with a group it could not list"},
	{Name: "a discovery without the core group is complete", Edits: []mutationtest.Edit{
		{File: "../barrier/absence.go", From: "if !core {", To: "if !core && false {"}},
		CaughtBy: []string{"TestDiscoveryWithoutTheCoreGroupIsIncomplete"},
		Cause:    "a discovery without the core group counted as complete"},
	{Name: "the recorded resources are not listed", Edits: []mutationtest.Edit{
		{File: "../barrier/absence.go", From: "out := append([]schema.GroupVersionResource{}, recorded...)", To: "out := append([]schema.GroupVersionResource{}, recorded[:0]...)"}},
		CaughtBy: []string{"TestRecordedResourceIsListedEvenWhenDiscoveryOmitsIt"},
		Cause:    "a resource the operator wrote to went unlisted"},
	{Name: "a resource that failed to list is left out", Edits: []mutationtest.Edit{
		{File: "../barrier/absence.go", From: "return nil, fmt.Errorf(\"%w: list %s in %s: %w\", ErrIncompleteListing, gvr, namespace, err)", To: "continue"}},
		CaughtBy: []string{"TestFailedListingIsNotAbsence"},
		Cause:    "the environment was finished without listing its configmaps"},
	{Name: "a first page is the whole listing", Edits: []mutationtest.Edit{
		{File: "../barrier/absence.go", From: "if list.GetContinue() != \"\" {", To: "if list.GetContinue() != \"\" && false {"}},
		CaughtBy: []string{"TestPagedListingIsIncomplete"},
		Cause:    "a first page counted as the whole listing"},
	{Name: "an active namespace is listed like a terminating one", Edits: []mutationtest.Edit{
		{File: "../barrier/absence.go", From: "case ns.Status.Phase != corev1.NamespaceTerminating:", To: "case false:"}},
		CaughtBy: []string{"TestAbsenceNeedsATerminatingNamespaceListedEmpty"},
		Cause:    "an active namespace counted as absent"},
	{Name: "a gone namespace is taken for empty", Edits: []mutationtest.Edit{
		{File: "../barrier/absence.go", From: `return Absence{}, fmt.Errorf("%w: namespace %s is gone and its hold was never released: nothing shows it was empty", ErrNotAbsent, name)`, To: "continue"}},
		CaughtBy: []string{"TestGoneNamespaceWithoutReleaseIsNoProof"},
		Cause:    "a namespace gone without its release proved the environment absent"},
	{Name: "objects left in the namespace are ignored", Edits: []mutationtest.Edit{
		{File: "../barrier/absence.go", From: "if len(remaining) > 0 {", To: "if len(remaining) > 0 && false {"}},
		CaughtBy: []string{"TestAbsenceNeedsATerminatingNamespaceListedEmpty"},
		Cause:    "a namespace with an object left counted as absent"},
	{Name: "the barrier does not record the resources it admits", Edits: []mutationtest.Edit{
		{File: "../barrier/record.go", From: "if !slices.Contains(r.Resources, res) {", To: "if !slices.Contains(r.Resources, res) && false {"}},
		CaughtBy: []string{"TestRecordedResourceIsListedEvenWhenDiscoveryOmitsIt"},
		Cause:    "a resource the operator wrote to went unlisted"},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
