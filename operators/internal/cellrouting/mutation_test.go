// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellrouting

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

const (
	writerFactory = "registry_writer_factory.go"
	credentialCRD = "../../config/crd/bases/runtime.getloopscale.com_clustercredentials.yaml"
	cellRBAC      = "../../../charts/loop-runtime-admission-policies/templates/rbac-cell-delivery.yaml"
)

// The negative controls of the registry writer's credential: each mutant breaks one guard and
// names the tests that must fail with it, and what they must say (see package mutationtest).
var mutants = []mutationtest.Mutant{
	{Name: "a writer cell exports no renewal failures before its first", Edits: []mutationtest.Edit{
		{File: writerFactory, From: "\tregistryWriterRenewalFailures.WithLabelValues(cellID)\n", To: ""}},
		CaughtBy: []string{"TestTheRenewalFailuresOfEachWriterCellStartAtZero"},
		Cause:    "have 0 series after the factory reached cell-1"},
	{Name: "the writer is reached with the cell's GitOps kubeconfig", Edits: []mutationtest.Edit{
		{File: writerFactory, From: "ref := cc.Spec.RegistryWriter.SecretRef", To: "ref := cc.Spec.SecretRef"}},
		CaughtBy: []string{"TestRegistryWriterFactoryReachesTheCellAsTheWriterBeforeHalfTheLifetime"},
		Cause:    "want the writer's from cell-1-registry-writer-kubeconfig"},
	{Name: "the token is never renewed", Edits: []mutationtest.Edit{
		{File: writerFactory, From: "if !now.Before(claims.renewAt()) {", To: "if false {"}},
		CaughtBy: []string{"TestRegistryWriterFactoryRenewsTheTokenAtHalfItsLifetime", "TestRegistryWriterFactoryRenewsEveryWriterCellOnItsOwn"},
		AnyCause: []string{"want one, as the writer itself", "want one, for cell-1 alone"}},
	{Name: "the token is renewed before half its lifetime", Edits: []mutationtest.Edit{
		{File: writerFactory, From: "return c.issued.Add(c.expiry.Sub(c.issued) / 2)", To: "return c.issued"}},
		CaughtBy: []string{"TestRegistryWriterFactoryReachesTheCellAsTheWriterBeforeHalfTheLifetime"},
		AnyCause: []string{"before half the lifetime, want none", "want the writer's from cell-1-registry-writer-kubeconfig"}},
	{Name: "the renewed token is not written back", Edits: []mutationtest.Edit{
		{File: writerFactory, From: "if err := f.Mgmt.Update(ctx, updated); err != nil {", To: "if err := error(nil); err != nil {"}},
		CaughtBy: []string{"TestRegistryWriterFactoryRenewsTheTokenAtHalfItsLifetime", "TestRegistryWriterFactoryRenewsEveryWriterCellOnItsOwn"},
		AnyCause: []string{"so a restart keeps it", "after RenewAll the Secret holds"}},
	{Name: "a token read from a lagging cache replaces the renewed one", Edits: []mutationtest.Edit{
		{File: writerFactory, From: "held.claims.expiry.After(claims.expiry)", To: "false"}},
		CaughtBy: []string{"TestRegistryWriterFactoryKeepsTheRenewedTokenWhileTheCacheLags"},
		Cause:    "while the cache held the old one, want 1"},
	{Name: "a failed renewal drops the held token", Edits: []mutationtest.Edit{
		{File: writerFactory, From: "registryWriterRenewalFailures.WithLabelValues(cellID).Inc()\n\t\t\tlog.FromContext(ctx).Error(err, \"renew the registry writer token; the held one stays in use\",", To: "return nil, err\n\t\t\tlog.FromContext(ctx).Error(err, \"renew the registry writer token; the held one stays in use\","}},
		CaughtBy: []string{"TestRegistryWriterFactoryKeepsTheHeldTokenWhenRenewalFails"},
		Cause:    "the cell refused the token request"},
	{Name: "an expired token is used", Edits: []mutationtest.Edit{
		{File: writerFactory, From: "if !now.Before(claims.expiry) {", To: "if false {"}},
		CaughtBy: []string{"TestRegistryWriterFactoryRefusesAnExpiredToken"},
		Cause:    "want ErrRegistryWriterTokenExpired"},
	{Name: "an Operator cell's credential may leave the writer out", Edits: []mutationtest.Edit{
		{File: credentialCRD, From: "!has(self.delivery) || self.delivery != ''Operator'' || has(self.registryWriter)", To: "true"}},
		CaughtBy: []string{"TestOperatorCellCredentialNamesItsRegistryWriter"},
		Cause:    "want it refused as invalid"},
	{Name: "the registry writer may issue a token of any ServiceAccount of its namespace", Edits: []mutationtest.Edit{
		{File: cellRBAC, From: "resourceNames: [{{ .Values.cellDelivery.registryWriterServiceAccount | quote }}]", To: "resourceNames: []"}},
		CaughtBy: []string{"TestRegistryWriterRenewsItsOwnTokenAndNoOther"},
		Cause:    "asks for a token of loop-runtime-ctrl-runtime: <nil>, want Forbidden"},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.RunWith(t, mutationtest.Config{Parallel: 2}, mutants)
}
