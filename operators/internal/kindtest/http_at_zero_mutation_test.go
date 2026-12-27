// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// httpAtZeroMutants each break one guard of the model's mode http0 in scaletozero
// (formal/delivery/ApplyDesign.tla). They run in a kind cell of their own, with the tests of
// HTTP at zero (operator-apply-kind.yml, shard http0). GFenceFresh, the fence of the way out,
// is caught in envtest (scalebounds, TestLeaveFencesAWriteOfScaleDecidedAtZero): in a kind
// cell KEDA's own writes of /scale move the Deployment's resourceVersion too.
var httpAtZeroMutants = []mutationtest.Mutant{
	{Name: "GRouteAfterTable: the route moves before the interceptor routes the app", Edits: []mutationtest.Edit{
		{File: "../scaletozero/scaletozero.go", From: "if err := m.Probe(ctx, app); err != nil {\n\t\t\treturn false, fmt.Errorf(\"%w: the interceptor does not route",
			To: "if err := m.Probe(ctx, app); err != nil && false {\n\t\t\treturn false, fmt.Errorf(\"%w: the interceptor does not route"}},
		CaughtBy: []string{"TestHTTPAtZeroStepsWaitForTheirConditions"},
		Cause:    "before the interceptor routed the app"},
	{Name: "GMinAfterRoute: minimum 0 before every router serves the interceptor", Edits: []mutationtest.Edit{
		{File: "../scaletozero/scaletozero.go", From: "if err := m.served(ctx, app, st.ingress, app.Interceptor); err != nil {",
			To: "if err := m.served(ctx, app, st.ingress, app.Interceptor); err != nil && false {"}},
		CaughtBy: []string{"TestHTTPAtZeroStepsWaitForTheirConditions"},
		Cause:    "was written before every router served the interceptor"},
	{Name: "GWakeFirst: the HTTP trigger goes while the route is on the interceptor", Edits: []mutationtest.Edit{
		{File: "../scaletozero/scaletozero.go", From: "triggers := append(runtimeCopy(to.Triggers), app.Trigger)",
			To: "triggers := runtimeCopy(to.Triggers)"}},
		CaughtBy: []string{"TestHTTPAtZeroStepsWaitForTheirConditions"},
		Cause:    "without the HTTP one"},
	{Name: "RouteToService: the route goes back before the floor's replicas are available", Edits: []mutationtest.Edit{
		{File: "../scaletozero/scaletozero.go", From: "seen, err := m.available(ctx, app, int32(to.Min), 0)\n\t\tif err != nil {",
			To: "seen, err := m.available(ctx, app, int32(to.Min), 0)\n\t\tif err != nil && false {"},
		{File: "../scaletozero/scaletozero.go", From: "if _, err := m.available(ctx, app, floor, seen); err != nil {",
			To: "if _, err := m.available(ctx, app, floor, seen); err != nil && false {"}},
		CaughtBy: []string{"TestHTTPAtZeroStepsWaitForTheirConditions"},
		Cause:    "replicas available"},
	{Name: "GDropAfterRoute: the trigger and the InterceptorRoute go before every router serves the Service", Edits: []mutationtest.Edit{
		{File: "../scaletozero/scaletozero.go", From: "if err := m.served(ctx, app, st.ingress, app.Name); err != nil {",
			To: "if err := m.served(ctx, app, st.ingress, app.Name); err != nil && false {"}},
		CaughtBy: []string{"TestHTTPAtZeroStepsWaitForTheirConditions"},
		Cause:    "went before every router served the Service"},
	{Name: "GDropAfterRoute: the InterceptorRoute goes with a request pending", Edits: []mutationtest.Edit{
		{File: "../scaletozero/scaletozero.go", From: "if pending > 0 {", To: "if pending > 0 && false {"}},
		CaughtBy: []string{"TestHTTPAtZeroStepsWaitForTheirConditions"},
		Cause:    "was removed while the interceptor held a request"},
}

func TestHTTPAtZeroMutationsAreCaught(t *testing.T) {
	mutationtest.RunWith(t, mutationtest.Config{Tags: []string{"kind"}, Parallel: 1, MutantTimeout: 4 * time.Minute}, httpAtZeroMutants)
}
