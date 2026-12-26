// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// pauseMutants each break one step of pausing.Mode. They run in a kind cell of their own,
// with the pause test (operator-apply-kind.yml, shard pause).
var pauseMutants = []mutationtest.Mutant{
	{Name: "the paused app is routed through the interceptor", Edits: []mutationtest.Edit{
		{File: "../pausing/pausing.go", From: "if !ingressroute.LeadsTo(ingress, app.Paused) {",
			To: "if app.Paused = app.Interceptor; !ingressroute.LeadsTo(ingress, app.Paused) {"}},
		CaughtBy: []string{"TestPauseAnswersThePausedPageAndResumeRestoresTheScale"},
		Cause:    "Client.Timeout exceeded"},
	{Name: "the route moves before the paused responder answers", Edits: []mutationtest.Edit{
		{File: "../pausing/pausing.go", From: "if err := m.PausedProbe(ctx); err != nil {", To: "if err := error(nil); err != nil {"}},
		CaughtBy: []string{"TestPauseAnswersThePausedPageAndResumeRestoresTheScale"},
		Cause:    "before the paused responder answered"},
	{Name: "the pause comes before every router serves the paused page", Edits: []mutationtest.Edit{
		{File: "../pausing/pausing.go", From: "if err := ingressroute.Served(ctx, m.Routers, ingress, app.EntryPoint, app.Paused); err != nil {",
			To: "if err := error(nil); err != nil {"}},
		CaughtBy: []string{"TestPauseAnswersThePausedPageAndResumeRestoresTheScale"},
		Cause:    "while no router served the paused page"},
	{Name: "the pause reports done before its certification", Edits: []mutationtest.Edit{
		{File: "../pausing/pausing.go", From: "if err := m.Chain.CertifyPause(ctx, app.Namespace, app.Name); err != nil {",
			To: "if err := error(nil); err != nil {"}},
		CaughtBy: []string{"TestPauseAnswersThePausedPageAndResumeRestoresTheScale"},
		Cause:    "reported done with"},
	{Name: "the route goes back to the Service before the replicas are available", Edits: []mutationtest.Edit{
		{File: "../pausing/pausing.go", From: "if err := m.available(ctx, app, floor); err != nil {", To: "if err := error(nil); err != nil {"}},
		CaughtBy: []string{"TestPauseAnswersThePausedPageAndResumeRestoresTheScale"},
		Cause:    "went back to its Service with"},
	{Name: "resume moves the route before the pause ends", Edits: []mutationtest.Edit{
		{File: "../pausing/pausing.go", From: "if changed, err := m.unpause(ctx, app); changed || err != nil {",
			To: "if changed, err := false, error(nil); changed || err != nil {"}},
		CaughtBy: []string{"TestPauseAnswersThePausedPageAndResumeRestoresTheScale"},
		Cause:    "resume web: not done within"},
}

func TestPauseMutationsAreCaught(t *testing.T) {
	mutationtest.RunWith(t, mutationtest.Config{Tags: []string{"kind"}, Parallel: 1, MutantTimeout: 8 * time.Minute}, pauseMutants)
}
