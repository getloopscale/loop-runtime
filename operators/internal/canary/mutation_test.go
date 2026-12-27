// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package canary_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls: each mutant breaks one guard of the canary, under the name of the
// guard of formal/delivery/ApplyDesign.tla it implements, and names the tests that must fail.
var mutants = []mutationtest.Mutant{
	{Name: "GPublishBeforeAdvance: a step is published before the last one is certified", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\t\tif !s.certified(o) {\n\t\t\treturn s.judge(o)\n\t\t}\n\t\tif o.Step == s.Last {",
			To: "\t\tif o.Step == s.Last {"}},
		CaughtBy: []string{"TestEveryStepIsCertifiedBeforeTheNext", "TestCanaryRecoversFromMissingWeightedService", "TestNewLeaderGoesOnFromTheStoredStep"}},
	// Operator upgrade and rollback (formal/delivery/OperatorUpgrade.tla).
	{Name: "a new leader's Start records a started promotion again", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "\t\tif ok {\n\t\t\treturn s, nil\n\t\t}\n\t\treturn Started(id, len(c.Promotion.Steps)-1), nil", To: "\t\treturn Started(id, len(c.Promotion.Steps)-1), nil"}},
		CaughtBy: []string{"TestNewLeaderGoesOnFromTheStoredStep"},
		Cause:    "the new leader"},
	{Name: "CheckLossless: an older operator decodes a newer operator's state into its own", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "\tdec.DisallowUnknownFields()\n", To: ""}},
		CaughtBy: []string{"TestOlderOperatorRefusesAPromotionStateItCannotRead"},
		Cause:    "was written back as"},
	{Name: "GResumeExact: the recovery resumes on the frozen step before it is certified", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\t\tif !s.certified(o) {\n\t\t\treturn s.judge(o)\n\t\t}\n\t\treturn Decision{Kind: Resume}",
			To: "\t\treturn Decision{Kind: Resume}"}},
		CaughtBy: []string{"TestCanaryRecoversFromMissingWeightedService", "TestLossDuringTheStartBringsBackStepZero"}},
	{Name: "VerifyEndpoints: the recovery verifies step 0 before it publishes the frozen step", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\t\tif o.Step != s.Frozen {\n", To: "\t\tif o.Step != s.Frozen && o.Step != 0 {\n"}},
		CaughtBy: []string{"TestCanaryRecoversFromMissingWeightedService", "TestRecoveryVerifiesOnlyTheFrozenStep"}},
	{Name: "GInvalidateOnLoss: evidence of another generation and object certifies", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "if e.Generation != s.Generation || e.UID != s.WeightedUID || !o.Present || o.UID != e.UID || o.Version != e.Version || o.Step != e.Step {", To: "if !o.Present || o.Step != e.Step {"}},
		CaughtBy: []string{"TestCanaryRecoversFromMissingWeightedService", "TestVerificationOfAReplacedObjectCertifiesNothing"},
		Cause:    "of an older generation certified"},
	{Name: "a loss freezes the step published, not the step certified", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\t\tn.Frozen = s.Verified\n", To: "\t\tn.Frozen = s.Verified + 1\n"}},
		CaughtBy: []string{"TestCanaryRecoversFromMissingWeightedService", "TestWeightsThatAreNoStepAreALoss"}},
	{Name: "a loss in the middle of a recovery forgets the frozen step", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\tif s.Phase == PhaseProgress {\n\t\tn.Phase = PhaseRecovering\n", To: "\tif true {\n\t\tn.Phase = PhaseRecovering\n"}},
		CaughtBy: []string{"TestLossDuringTheStartBringsBackStepZero"}},
	{Name: "weights that are no step are taken as served", Edits: []mutationtest.Edit{
		{File: "decide.go", From: " || o.Step < 0 || !s.published(o.Step) {", To: " || (o.Step >= 0 && !s.published(o.Step)) {"}},
		CaughtBy: []string{"TestWeightsThatAreNoStepAreALoss"}},
	{Name: "GSingleWeightWriter: a step the operator did not publish is verified", Edits: []mutationtest.Edit{
		{File: "decide.go", From: " || o.Step < 0 || !s.published(o.Step) {", To: " || o.Step < 0 {"}},
		CaughtBy: []string{"TestStepTheOperatorDidNotPublishIsALoss"}},
	{Name: "the last step certified ends the promotion and ignores a loss", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\tif s.WeightedUID == \"\" {\n\t\tswitch {", To: "\tif s.Phase == PhaseProgress && s.Verified == s.Last && s.VerifiedGeneration == s.Generation {\n\t\treturn Decision{Kind: Wait}\n\t}\n\tif s.WeightedUID == \"\" {\n\t\tswitch {"}},
		CaughtBy: []string{"TestLossAtTheLastStepIsRecovered"}},
	{Name: "a step is certified on the evidence of another step", Edits: []mutationtest.Edit{
		{File: "decide.go", From: " || o.Step != e.Step {", To: " {"}},
		CaughtBy: []string{"TestCertificationNeedsTheStepThatIsPublished"}},
	{Name: "a state change lands on a state that moved since the decision", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\tif cur != decided {\n", To: "\tif false {\n"}},
		CaughtBy: []string{"TestChangeLandsOnlyOnTheStateItWasDecidedOn", "TestLateVerificationNeverOverwritesALaterCertification"}},
	{Name: "the object is read once, after the state", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "\tif !sameVersion(first, obj) {\n", To: "\tif first != nil && false {\n"}},
		CaughtBy: []string{"TestReconcileNeverRemovesAnObjectBoundMeanwhile"}},
	{Name: "an object no state binds is adopted", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "\t\t\terr = cl.remove(ctx, obj)\n", To: "\t\t\terr = c.commit(ctx, cl, cur0(ctx, cl), func(cur State) (State, error) { return cur.Bound(obj.GetUID()), nil })\n"}, {File: "canary.go", From: "// live is the cluster", To: "func cur0(ctx context.Context, cl cluster) State { s, _, _ := cl.state(ctx); return s }\n\n// live is the cluster"}},
		CaughtBy: []string{"TestObjectCreatedButNotBoundIsRemoved"}},
	{Name: "the verification certifies on the object it read before the routers", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "return cur.Certified(e, c.observe(after, s.Generation))", To: "_ = after\n\t\treturn cur.Certified(e, o)"}},
		CaughtBy: []string{"TestVerificationOfAReplacedObjectCertifiesNothing"}},
	{Name: "the promotion goes on with other objects than it started with", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "\tif id != s.Identity {\n", To: "\tif false {\n"}},
		CaughtBy: []string{"TestChangedIdentityStopsThePromotion"}},
	{Name: "a long namespace and name make a key the ConfigMap refuses", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "\tif len(k) <= validation.DNS1123SubdomainMaxLength {\n", To: "\tif len(k) <= 2*validation.DNS1123SubdomainMaxLength {\n"}},
		CaughtBy: []string{"TestStateKeyIsAConfigMapKey"}},
	{Name: "a certification holds for any version of the object", Edits: []mutationtest.Edit{
		{File: "decide.go", From: " && s.VerifiedUID == o.UID && s.VerifiedVersion == o.Version\n", To: " && s.VerifiedUID == o.UID\n"}},
		CaughtBy: []string{"TestCertificationHoldsForTheVersionItWasTakenOn"}},
	{Name: "step 0 stays a publication of the recovery after the frozen step is certified", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "(step == 0 && s.VerifiedGeneration != s.Generation)", To: "step == 0"}},
		CaughtBy: []string{"TestCertificationHoldsForTheVersionItWasTakenOn"}},
	{Name: "a creation recorded and never bound is forgotten when its object is gone", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\t\tcase s.Creating:\n\t\t\treturn Decision{Kind: RecordLoss}\n", To: ""}},
		CaughtBy: []string{"TestCreationLostBeforeItsBindingIsALoss"}},
	{Name: "a removal keeps the generation", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\tn.Generation++\n\tn.Creating, n.Removing = false, uid\n", To: "\tn.Creating, n.Removing = false, uid\n"}},
		CaughtBy: []string{"TestUnboundObjectIsRemovedNeverBound"}},
	{Name: "a removal is carried out without being recorded", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "\t\tif s.Removing != obj.GetUID() {\n", To: "\t\tif false {\n"}},
		CaughtBy: []string{"TestRemovalNeverDeletesAnObjectBoundAfterTheSnapshot"}},
	{Name: "the weights are the same in every generation", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "(100 - p.Steps[step]) * generation, p.Candidate: p.Steps[step] * generation}", To: "(100 - p.Steps[step]) + 0*generation, p.Candidate: p.Steps[step]}"}},
		CaughtBy: []string{"TestWeightsTellTheGenerationsApart"}},
	{Name: "the weighted object is created without the promotion's labels", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "\tfresh.SetLabels(maps.Clone(c.Promotion.Labels))\n", To: "\t_ = maps.Clone(c.Promotion.Labels)\n"}},
		CaughtBy: []string{"TestCreatedObjectCarriesThePromotionLabels"}},
	{Name: "the weights move without the routers serving the step they leave", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "\t\tif err := cl.serves(ctx, c.Promotion.Weights(o.Step, s.Generation)); err != nil {\n", To: "\t\tif err := cl.serves(ctx, c.Promotion.Weights(o.Step, s.Generation)); false {\n\t\t\t_ = err\n"}},
		CaughtBy: []string{"TestRecoveryProvesTheRecreatedObjectBeforeRepublishing", "TestStepThatStoppedBeingServedDoesNotAdvance"}},
	// The analysis of each step (ApplyDesign.tla: StartAnalysis, AnalysisMatches,
	// CommitVerified).
	{Name: "a step the candidate takes traffic in is certified without an analysis", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "\tif c.Promotion.Analysis == nil || c.Promotion.Steps[step] == 0 {\n", To: "\tif true {\n"}},
		CaughtBy: []string{"TestStepIsCertifiedOnlyOnItsOwnAnalysis"}},
	{Name: "GAnalysisCurrent: the analysis of another generation, object or version judges the step", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\tif a.Run == 0 || a.Evidence != (Evidence{Generation: s.Generation, UID: o.UID, Version: o.Version, Step: o.Step}) {\n", To: "\tif a.Run == 0 || a.Evidence.Step != o.Step {\n"}},
		CaughtBy: []string{"TestAnalysisOfAnotherVersionCertifiesNothing"}},
	{Name: "GResultBound: the result of a run the state does not bind judges the step", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\tcase !r.Present || r.UID != a.RunUID:\n", To: "\tcase !r.Present:\n"}},
		CaughtBy: []string{"TestReplacedAnalysisRunCertifiesNothing"}},
	{Name: "a run created and never bound is adopted", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\t\treturn Decision{Kind: RemoveRun, Step: o.Step, UID: r.UID}\n", To: "\t\treturn Decision{Kind: Certify, Step: o.Step}\n"}},
		CaughtBy: []string{"TestUnboundAnalysisRunIsRemovedNeverBound"}},
	{Name: "a removal of a run is carried out without asking for another first", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "\t\tif err = c.commit(ctx, cl, s, func(cur State) (State, error) { return cur.Renewed(), nil }); err == nil {\n\t\t\terr = cl.removeRun(ctx, r)\n", To: "\t\tif err = cl.removeRun(ctx, r); err == nil {\n"}},
		CaughtBy: []string{"TestRunRemovalNeverDeletesARunBoundAfterTheRead"}},
	{Name: "a failed analysis is forgotten after a loss", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\tif s.Failed != \"\" {\n\t\treturn Decision{Kind: Stop}\n\t}\n", To: ""}},
		CaughtBy: []string{"TestFailedAnalysisStopsThePromotion"}},
	// The hold on an Inconclusive analysis.
	{Name: "an inconclusive analysis stops the promotion", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\tcase r.Phase == RunFailed || r.Phase == RunError:\n", To: "\tcase r.Phase == RunFailed || r.Phase == RunError || r.Phase == RunInconclusive:\n"}},
		CaughtBy: []string{"TestInconclusiveAnalysisHoldsThePromotion"}},
	{Name: "an inconclusive analysis lets the promotion wait", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\tcase r.Phase == RunInconclusive:\n\t\treturn Decision{Kind: RecordHold, Step: o.Step}\n", To: ""}},
		CaughtBy: []string{"TestInconclusiveAnalysisHoldsThePromotion"}},
	{Name: "the hold does not name the generation it ended in", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "Generation: s.Analysis.Evidence.Generation, Run:", To: "Generation: 0, Run:"}},
		CaughtBy: []string{"TestInconclusiveAnalysisHoldsThePromotion"}},
	{Name: "a held promotion renews its run without the administrator's action", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\tcase RecordLoss, Remove, Create, Publish:\n", To: "\tcase RecordLoss, Remove, Create, Publish, RenewRun:\n"}},
		CaughtBy: []string{"TestInconclusiveAnalysisHoldsThePromotion"}},
	{Name: "the recovery of a held promotion starts an analysis", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\tcase RecordLoss, Remove, Create, Publish:\n", To: "\tcase RecordLoss, Remove, Create, Publish, Verify:\n"}},
		CaughtBy: []string{"TestHeldPromotionRecoversALossAndStaysHeld"}},
	{Name: "a held promotion leaves a loss unrecovered", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "if d := s.next(o); recovers(d) {", To: "if d := s.next(o); false && recovers(d) {"}},
		CaughtBy: []string{"TestHeldPromotionRecoversALossAndStaysHeld"}},
	{Name: "a held promotion is continued without the administrator's action", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\t\tif o.Continue == s.Held {\n", To: "\t\tif true {\n"}},
		CaughtBy: []string{"TestInconclusiveAnalysisHoldsThePromotion", "TestContinueAsksForANewRunOnlyOnTheAdministratorsAction"}},
	{Name: "a continue spent on one hold continues the next one", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\t\tif o.Continue == s.Held {\n", To: "\t\tif o.Continue != (Hold{}) && o.Continue.Step == s.Held.Step {\n"}},
		CaughtBy: []string{"TestContinueAsksForANewRunOnlyOnTheAdministratorsAction"}},
	{Name: "a continue judges the held step on the held run again", Edits: []mutationtest.Edit{
		{File: "decide.go", From: "\tif s.Analysis.Run == s.Held.Run {\n", To: "\tif false {\n"}},
		CaughtBy: []string{"TestContinueAsksForANewRunOnlyOnTheAdministratorsAction"}},
	{Name: "the certification on an analysis does not read the object again", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "return cur.Certified(s.Analysis.Evidence, c.observe(after, s.Generation))", To: "_ = after\n\t\treturn cur.Certified(s.Analysis.Evidence, Observation{Present: true, UID: s.Analysis.Evidence.UID, Version: s.Analysis.Evidence.Version, Step: s.Analysis.Evidence.Step})"}},
		CaughtBy: []string{"TestCertificationOnAnAnalysisReadsTheObjectAgain"}},
	{Name: "GAnalysisBarrier: an AnalysisRun is created outside the barrier", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "\t_, err := l.c.Writer.Create(ctx, obj)\n\treturn err\n}\n\nfunc (l live) removeRun", To: "\treturn l.c.Writer.Client.Create(ctx, obj)\n}\n\nfunc (l live) removeRun"}},
		CaughtBy: []string{"TestAnalysisRunIsCreatedThroughTheBarrier"}},
	{Name: "an AnalysisRun is created without the promotion's labels", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "\tr.SetLabels(maps.Clone(c.Promotion.Labels))\n", To: ""}},
		CaughtBy: []string{"TestAnalysisRunCarriesTheSpecAndLabels"}},
	// The promotion's own steps and analysis (FromSnapshot).
	{Name: "a promotion goes on with other steps than it started with", Edits: []mutationtest.Edit{
		{File: "canary.go", From: "\tif got := c.Promotion.stepsKey(); got != s.Identity.Steps || s.Last != len(c.Promotion.Steps)-1 {\n", To: "\tif got := c.Promotion.stepsKey(); false && got != s.Identity.Steps {\n"}},
		CaughtBy: []string{"TestPromotionGoesOnOnlyWithTheStepsItStartedWith"}},
	{Name: "a promotion starts with steps that do not go from 0 to 100", Edits: []mutationtest.Edit{
		{File: "promotion.go", From: "\tif len(p.Steps) < 2 || p.Steps[0] != 0 || p.Steps[len(p.Steps)-1] != 100 {\n", To: "\tif len(p.Steps) < 2 {\n"}},
		CaughtBy: []string{"TestPromotionWithInvalidStepsIsRefused"}},
	{Name: "a promotion starts with steps that do not go up", Edits: []mutationtest.Edit{
		{File: "promotion.go", From: "\t\tif p.Steps[i] <= p.Steps[i-1] {\n", To: "\t\tif p.Steps[i] < p.Steps[i-1] {\n"}},
		CaughtBy: []string{"TestPromotionWithInvalidStepsIsRefused"}},
	{Name: "the run leaves the candidate's argument empty", Edits: []mutationtest.Edit{
		{File: "promotion.go", From: "\t\t\targ[\"value\"] = p.CandidateTraefikService()\n", To: ""}},
		CaughtBy: []string{"TestPromotionRunsTheStepsAndAnalysisOfTheSnapshot"}},
	{Name: "an argument the operator cannot fill is sent without a value", Edits: []mutationtest.Edit{
		{File: "promotion.go", From: "\t\tcase !value && !valueFrom:\n", To: "\t\tcase false:\n"}},
		CaughtBy: []string{"TestAnalysisArgumentsTheOperatorCannotFillAreRefused"}},
	{Name: "the run's spec is the promotion's analysis itself", Edits: []mutationtest.Edit{
		{File: "promotion.go", From: "\tspec := runtime.DeepCopyJSON(p.Analysis)\n", To: "\tspec := p.Analysis\n\t_ = runtime.DeepCopyJSON\n"}},
		CaughtBy: []string{"TestAnalysisArgumentsTheOperatorCannotFillAreRefused"}},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
