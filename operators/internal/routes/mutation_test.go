// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls: each mutant breaks one guard of the production code and names the
// tests that must fail with it, and what they must say (see package mutationtest). A cause is
// what the test prints only when the guard is gone: "(<nil>)" is srv-r1 taken for drained.
var mutants = []mutationtest.Mutant{
	{Name: "the probe skips a router pod it cannot reach", Edits: []mutationtest.Edit{
		{File: "probe.go", From: "\tif _, err := way.address(); err != nil {\n\t\treturn fmt.Errorf(\"%w: router pod %s/%s cannot be reached: %w\", ErrNotConverged, pod.Namespace, pod.Name, err)", To: "\tif _, err := way.address(); err != nil {\n\t\treturn nil\n\t\treturn fmt.Errorf(\"%w: router pod %s/%s cannot be reached: %w\", ErrNotConverged, pod.Namespace, pod.Name, err)"}},
		CaughtBy: []string{"TestARouterThePortForwardCannotReachHoldsTheRoute"}, Cause: "cannot be reached"},
	{Name: "the probe asks only the first router pod", Edits: []mutationtest.Edit{
		{File: "probe.go", From: "\t\tasked++\n\t}", To: "\t\tasked++\n\t\tbreak\n\t}"}},
		CaughtBy: []string{"TestOneRouterOnTheOldInstanceHoldsTheRoute"}, Cause: "the second router serves revision 1"},
	{Name: "the probe counts answers that are not in a row", Edits: []mutationtest.Edit{
		{File: "probe.go", From: "\t\t\trun, last = 0, fmt.Sprintf(\"%s %q\", RevisionHeader, got.revision)", To: "\t\t\tlast = fmt.Sprintf(\"%s %q\", RevisionHeader, got.revision)"}},
		CaughtBy: []string{"TestAnswersMustComeInARow"}, Cause: "a router that alternates"},
	{Name: "the probe refuses a 5xx on the instance's route", Edits: []mutationtest.Edit{
		{File: "probe.go", From: "\t\tcase !slices.Equal(got.revision, []string{want}):", To: "\t\tcase got.status >= 500:\n\t\t\trun, last = 0, fmt.Sprintf(\"status %d\", got.status)\n\t\tcase !slices.Equal(got.revision, []string{want}):"}},
		CaughtBy: []string{"TestOnlyTheInstancesOwnAnswerCounts"}, Cause: "status 502"},
	{Name: "the probe takes any revision", Edits: []mutationtest.Edit{
		{File: "probe.go", From: "case !slices.Equal(got.revision, []string{want}):", To: "case len(got.revision) == 0 && !slices.Equal(got.revision, []string{want}):"}},
		CaughtBy: []string{"TestOnlyTheInstancesOwnAnswerCounts", "TestOneRouterOnTheOldInstanceHoldsTheRoute"}, Cause: "ErrNotConverged"},
	{Name: "the probe proves a route with no router to ask", Edits: []mutationtest.Edit{
		{File: "probe.go", From: "\tif asked == 0 {\n", To: "\tif asked < 0 {\n"}},
		CaughtBy: []string{"TestNoRouterToAskProvesNothing"}, Cause: "no router pod"},
	{Name: "the probe asks one host of the route", Edits: []mutationtest.Edit{
		{File: "probe.go", From: "\t\tif err := p.servesOn(ctx, pod, way, host, route.Revision, route.Instance); err != nil {\n\t\t\treturn err\n\t\t}\n", To: "\t\tif err := p.servesOn(ctx, pod, way, host, route.Revision, route.Instance); err != nil {\n\t\t\treturn err\n\t\t}\n\t\tbreak\n"}},
		CaughtBy: []string{"TestEveryRouterServingTheInstanceConverges"}, Cause: "want 3 per host"},
	{Name: "a forward that died is dialed again", Edits: []mutationtest.Edit{
		{File: "probe.go", From: "\t\t\t// A forward that died refuses the dial: one more forward, for this request.\n\t\t\tway.close()\n", To: "\t\t\t// A forward that died refuses the dial: one more forward, for this request.\n"}},
		CaughtBy: []string{"TestAPortForwardThatDiesIsOpenedAgain"}, Cause: "want converged"},
	{Name: "a disabled weighted service serves its weights", Edits: []mutationtest.Edit{
		{File: "weights.go", From: "if wrr.Status == \"disabled\" {", To: "if false {"}},
		CaughtBy: []string{"TestReplicaThatCannotShowItsWeightsServesNone"}},
	{Name: "a child that no Service built is weighed under its own name", Edits: []mutationtest.Edit{
		{File: "weights.go", From: "\t\tservice := svc.service(namespace)\n", To: "\t\tservice := svc.service(namespace)\n\t\tif service == \"\" {\n\t\t\tservice = child.Name\n\t\t}\n"}},
		CaughtBy: []string{"TestReplicaThatCannotShowItsWeightsServesNone"}},
	{Name: "the weighted service of another TraefikService is read", Edits: []mutationtest.Edit{
		{File: "weights.go", From: "!svc.builtFrom(\"traefik.io\", \"TraefikService\", namespace, name, \"/spec\")", To: "!svc.builtFrom(\"traefik.io\", \"TraefikService\", namespace, \"\", \"\") && false"}},
		CaughtBy: []string{"TestReplicaThatCannotShowItsWeightsServesNone"}},
	{Name: "a child without a weight is weighed zero", Edits: []mutationtest.Edit{
		{File: "weights.go", From: "weight := int64(1)", To: "weight := int64(0)"}},
		CaughtBy: []string{"TestServedWeightsGoByTheServicesOfTheChildren"}},
	{Name: "weights no route carries are served", Edits: []mutationtest.Edit{
		{File: "weights.go", From: "\tif err := carried(c.Routers, *wrr, rule, entryPoint); err != nil {\n", To: "\tif err := carried(c.Routers, *wrr, rule, entryPoint); err != nil && false {\n"}},
		CaughtBy: []string{"TestWeightsNoRouteCarriesAreNotServed"}},
	{Name: "a route of the same rule that outranks the weighted one is ignored", Edits: []mutationtest.Edit{
		{File: "weights.go", From: "r.competes(o) && o.rank() >= r.rank()", To: "r.competes(o) && o.rank() > r.rank()+1000"}},
		CaughtBy: []string{"TestWeightsNoRouteCarriesAreNotServed"}},
	{Name: "a route on another entry point competes", Edits: []mutationtest.Edit{
		{File: "weights.go", From: "\tif r.Rule != o.Rule {\n\t\treturn false\n\t}\n", To: "\tif r.Rule != o.Rule {\n\t\treturn false\n\t}\n\tif true {\n\t\treturn true\n\t}\n"}},
		CaughtBy: []string{"TestWeightsNoRouteCarriesAreNotServed"}},
	{Name: "a route of another rule carries the weights", Edits: []mutationtest.Edit{
		{File: "weights.go", From: "r.Status != \"enabled\" || r.Rule != rule ||", To: "r.Status != \"enabled\" ||"}},
		CaughtBy: []string{"TestWeightsNoRouteCarriesAreNotServed"}},
	{Name: "a server whose endpoint is no longer ready serves its Service", Edits: []mutationtest.Edit{
		{File: "weights.go", From: "\t\tif err != nil || !ready[u.Host] {\n", To: "\t\tif err != nil || u == nil {\n"}},
		CaughtBy: []string{"TestServerOfAnEndpointNoLongerReadyServesNothing"}},
	{Name: "an endpoint that is not ready or terminating counts as ready", Edits: []mutationtest.Edit{
		{File: "weights.go", From: "if (ep.Conditions.Ready != nil && !*ep.Conditions.Ready) || (ep.Conditions.Terminating != nil && *ep.Conditions.Terminating) {", To: "if false {"}},
		CaughtBy: []string{"TestReadyEndpointsAreTheReadyOnes"}},
	{Name: "a Service with only fenced endpoints serves its weight", Edits: []mutationtest.Edit{
		{File: "weights.go", From: "\t\tif server.Fenced {\n\t\t\tcontinue", To: "\t\tif false {\n\t\t\tcontinue"}},
		CaughtBy: []string{"TestServiceWithOnlyTerminatingEndpointsServesNothing"}},
	{Name: "a replica that installs a Service no route leads to is drained", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "\t\tif desired[name] {\n\t\t\tcontinue\n\t\t}", To: "\t\tif true {\n\t\t\tcontinue\n\t\t}"}},
		CaughtBy: []string{"TestRootInstalledOnOneReplicaIsStillRouted", "TestReplicaWhoseRoutesLagIsNotDrained", "TestDisabledServiceOfTheRootIsStillInstalled"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "a disabled service is not counted as installed", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "present[src.Name] = key\n", To: "if svc.Status != \"disabled\" {\n\t\t\t\t\tpresent[src.Name] = key\n\t\t\t\t}\n"}},
		CaughtBy: []string{"TestDisabledServiceOfTheRootIsStillInstalled"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "a replica that has not installed the desired routes is drained", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "if !serving[name] {", To: "if !serving[name] && false {"}},
		CaughtBy: []string{"TestReplicaWithoutTheDesiredRoutesIsNotDrained", "TestRouteThroughATraefikServiceIsRequiredInstalled"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "the Services of a TraefikService are not required installed", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "if ref.Provider == \"\" && !ref.traefikService && ref.Namespace == namespace {", To: "if ref.Provider == \"\" && !ref.traefikService && ref.Namespace == namespace && resource != resourceTraefikServices {"}},
		CaughtBy: []string{"TestRouteThroughATraefikServiceIsRequiredInstalled", "TestUnroutedTraefikServiceIsRequiredInstalled"},
		Cause:    "which no route leads to: its routes lag"},
	{Name: "a service with no source is told apart from the root's", Edits: []mutationtest.Edit{
		{File: "drain.go", From: " || len(svc.Metadata.Kubernetes.Sources) == 0 {", To: " {"}},
		CaughtBy: []string{"TestReplicaWithEmptySourcesIsNotDrained"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "the tap destinations of a Middleware are not read", Edits: []mutationtest.Edit{
		{File: "references.go", From: ", {\"spec\", \"tap\", \"request\", \"service\"}, {\"spec\", \"tap\", \"response\", \"service\"}}", To: "}"}},
		CaughtBy: []string{"TestReferencesReadEveryServiceOfARoutingObject", "TestRoutingObjectToTheRootIsNotDrained"},
		Cause:    "TestRoutingObjectToTheRootIsNotDrained/tap_request"},
	{Name: "a stalled read keeps its connection", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "context.AfterFunc(ctx, func() { _ = conn.Close() })", To: "_ = conn"}},
		CaughtBy: []string{"TestStalledPortForwardIsClosedWithTheRead"},
		Cause:    "the close of the stalled connection did not happen"},
	{Name: "a read with no deadline of its own is unbounded", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "ctx, cancel := context.WithTimeout(ctx, timeout)", To: "ctx, cancel := context.WithCancel(ctx)\n\t_ = timeout"}},
		CaughtBy: []string{"TestStalledPortForwardIsClosedWithTheRead"},
		Cause:    "the end of a read with no deadline of its own did not happen"},
	{Name: "a replica that does not answer is drained", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "raw, err := fetch(ctx, pod)\n\tif err != nil {\n", To: "raw, err := fetch(ctx, pod)\n\tif err != nil {\n\t\treturn nil\n\t}\n\tif false {\n"}},
		CaughtBy: []string{"TestReplicaThatDoesNotAnswerIsNotDrained"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "a replica that does not name its services' Services is drained", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "if len(svc.LoadBalancer) > 0 && kubernetesProvider(key) {", To: "if len(svc.LoadBalancer) > 0 && kubernetesProvider(key) && false {"}},
		CaughtBy: []string{"TestReplicaThatDoesNotNameItsServicesIsNotDrained"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "a routing object that names the root is not refused", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "if names(ref, namespace, root) {", To: "if names(ref, namespace, root) && false {"}},
		CaughtBy: []string{"TestRoutingObjectToTheRootIsNotDrained"},
		Cause:    "has not installed the routes to Service app/srv-r1"},
	{Name: "a reference by Service does not name the root", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "return ref.Namespace == namespace && ref.Name == root", To: "return false"}},
		CaughtBy: []string{"TestRoutingObjectToTheRootIsNotDrained"},
		Cause:    "has not installed the routes to Service app/srv-r1"},
	{Name: "a reference by provider name does not name the root", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "return ref.Name == prefix || strings.HasPrefix(ref.Name, prefix+\"-\")", To: "return false && ref.Name == prefix"}},
		CaughtBy: []string{"TestRoutingObjectToTheRootIsNotDrained"},
		Cause:    "TestRoutingObjectToTheRootIsNotDrained/provider_name"},
	{Name: "what is in flight on the root's pods is not read", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "return r.idle(ctx, namespace, root)", To: "return nil"}},
		CaughtBy: []string{"TestRequestInFlightOnAPodOfTheRootIsStillRouted"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "a request in flight does not hold the root", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "if n != 0 {", To: "if n < 0 {"}},
		CaughtBy: []string{"TestRequestInFlightOnAPodOfTheRootIsStillRouted", "TestTerminatingPodOfTheRootCountsItsRequests"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "a pod that does not report is taken for idle", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "return fmt.Errorf(\"%w: pod %s/%s did not report", To: "continue\n\t\t\t_ = fmt.Errorf(\"%w: pod %s/%s did not report"}},
		CaughtBy: []string{"TestPodThatDoesNotReportItsRequestsIsNotDrained"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "a terminating pod is skipped", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "pod.Status.Phase == corev1.PodFailed {", To: "pod.Status.Phase == corev1.PodFailed || pod.DeletionTimestamp != nil {"}},
		CaughtBy: []string{"TestTerminatingPodOfTheRootCountsItsRequests"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "another Service of the root's name is read", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "case root.UID != \"\" && svc.UID != root.UID:", To: "case false:"}},
		CaughtBy: []string{"TestServiceThatIsNotTheRootsOwnIsNotDrained"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "a Service with no selector is taken for idle", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "case len(svc.Spec.Selector) == 0:", To: "case false:"}},
		CaughtBy: []string{"TestServiceThatIsNotTheRootsOwnIsNotDrained"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "the pods of other Services are read", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "metav1.ListOptions{LabelSelector: labels.SelectorFromSet(svc.Spec.Selector).String()}", To: "metav1.ListOptions{LabelSelector: labels.Everything().String()}"}},
		CaughtBy: []string{"TestOnlyThePodsOfTheRootAreRead"},
		Cause:    "another revision's requests held srv-r1"},
	{Name: "the gauge is read from the sample of another listener or metric", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "if !ok || sample != inflightSample {", To: "if !ok || !strings.HasPrefix(sample, \"envoy_http_downstream_rq_active\") {"}},
		CaughtBy: []string{"TestInFlightIsReadFromTheGaugeSampleOnly"},
		Cause:    "parseInFlight("},
	{Name: "a pod without an address is skipped", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "if pod.Status.PodIP == \"\" {\n\t\t\treturn fmt.Errorf(", To: "if pod.Status.PodIP == \"\" {\n\t\t\tcontinue\n\t\t\treturn fmt.Errorf("}},
		CaughtBy: []string{"TestPodWithoutAnAddressIsNotDrained"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "the stats are read at another port of the sidecar", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "if p.Name == SidecarStatsPortName {", To: "if p.Name != \"\" {"}},
		CaughtBy: []string{"TestSidecarIsReadAtThePodsAddress"},
		Cause:    "SidecarInFlight = 0"},
	{Name: "an error status of the stats port is read as stats", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "if resp.StatusCode != http.StatusOK {", To: "if false {"}},
		CaughtBy: []string{"TestSidecarThatCannotBeReadIsAnError"},
		Cause:    "error status: read 0 requests in flight"},
	{Name: "a read of the stats has no deadline", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "ctx, cancel := context.WithTimeout(ctx, SidecarReadTimeout)", To: "ctx, cancel := context.WithCancel(ctx)"},
		{File: "sidecar.go", From: "c := http.Client{Timeout: SidecarReadTimeout}", To: "c := http.Client{}"}},
		CaughtBy: []string{"TestSidecarThatCannotBeReadIsAnError"},
		Cause:    "never answers: read 0 requests in flight"},
	{Name: "a Service port that bypasses the sidecar is taken for idle", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "if p.TargetPort.Type != intstr.String || p.TargetPort.StrVal != SidecarPortName {", To: "if false {"}},
		CaughtBy: []string{"TestServiceThatBypassesTheSidecarIsNotDrained"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "a port name the app also holds is taken for the sidecar's", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "return holders == 1 && sidecar", To: "return sidecar"}},
		CaughtBy: []string{"TestPodWhoseAppHoldsTheSidecarsPortNameIsNotDrained"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "the sidecar is built on a port it holds", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "if listen == held || appPort == held {", To: "if false && (listen == held || appPort == held) {"}},
		CaughtBy: []string{"TestSidecarRefusesThePortsItHolds"},
		Cause:    "in front of an app on 9090 was built"},
	{Name: "the sidecar's port name is taken for its listener", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "(c.Name == SidecarName && listensOn(c, p.ContainerPort))", To: "c.Name == SidecarName"}},
		CaughtBy: []string{"TestSidecarWhosePortIsNotItsListenerIsNotDrained"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "a redirect of the stats port is followed", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }", To: "c.CheckRedirect = nil"}},
		CaughtBy: []string{"TestSidecarThatRedirectsIsAnError"},
		Cause:    "the count of another stats port was taken"},
	{Name: "the stats policy is built without the operator's labels", Edits: []mutationtest.Edit{
		{File: "sidecar.go", From: "if len(readerPods) == 0 {", To: "if false {"}},
		CaughtBy: []string{"TestStatsPolicyNeedsTheOperatorsLabels"},
		Cause:    "a stats policy for the pods labelled"},
	{Name: "a cell with no router pod to read is drained", Edits: []mutationtest.Edit{
		{File: "drain.go", From: "if read == 0 {", To: "if read == 0 && false {"}},
		CaughtBy: []string{"TestNoRouterPodToReadIsNotDrained"},
		Cause:    "taken for drained (<nil>)"},
	{Name: "one ready server covers the others of the Service", Edits: []mutationtest.Edit{
		{File: "weights.go", From: "\t\tif err != nil || !ready[u.Host] {\n\t\t\treturn false\n\t\t}\n\t\tusable = true\n", To: "\t\tif err == nil && ready[u.Host] {\n\t\t\tusable = true\n\t\t}\n"}},
		CaughtBy: []string{"TestServerOfAnEndpointNoLongerReadyServesNothing"},
		Cause:    "a server that is gone"},
	{Name: "an endpoint is ready on any port", Edits: []mutationtest.Edit{
		{File: "weights.go", From: "\t\tif err != nil || !ready[u.Host] {\n", To: "\t\tif err != nil || !ready[u.Host] && !ready[u.Hostname()+\":9090\"] {\n"}},
		CaughtBy: []string{"TestServerOfAnEndpointNoLongerReadyServesNothing"},
		Cause:    "on its port"},
	{Name: "a route on any entry point carries the promoted traffic", Edits: []mutationtest.Edit{
		{File: "weights.go", From: " || r.Rule != rule || !slices.Contains(r.Using, entryPoint) {", To: " || r.Rule != rule {"}},
		CaughtBy: []string{"TestWeightsNoRouteCarriesAreNotServed"},
		Cause:    "a weighted route on entry point web"},
	{Name: "a candidate is asked without its instance header", Edits: []mutationtest.Edit{
		{File: "probe.go", From: "\tif instance != \"\" {\n\t\treq.Header.Set(InstanceHeader, instance)", To: "\tif instance == \"-\" {\n\t\treq.Header.Set(InstanceHeader, instance)"}},
		CaughtBy: []string{"TestACandidateIsAskedOnItsPortWithItsInstanceHeader"},
		Cause:    "want 0a1b2c3d on each"},
	{Name: "a stable route is asked with an instance header", Edits: []mutationtest.Edit{
		{File: "probe.go", From: "\tif instance != \"\" {\n\t\treq.Header.Set(InstanceHeader, instance)", To: "\tif true {\n\t\treq.Header.Set(InstanceHeader, \"x\"+instance)"}},
		CaughtBy: []string{"TestAStableRouteIsAskedWithNoInstanceHeader", "TestACandidateIsAskedOnItsPortWithItsInstanceHeader"},
		Cause:    "instance headers"},
	{Name: "a candidate is asked on the Prober's port", Edits: []mutationtest.Edit{
		{File: "probe.go", From: "\tport := route.Port\n", To: "\tport := \"\"\n"}},
		CaughtBy: []string{"TestACandidateIsAskedOnItsPortWithItsInstanceHeader"},
		Cause:    "want 9002 alone"},
	{Name: "a route is asked on its own port even when it names none", Edits: []mutationtest.Edit{
		{File: "probe.go", From: "\tif port == \"\" {\n\t\tport = p.Port\n\t}\n", To: ""}},
		CaughtBy: []string{"TestAStableRouteIsAskedWithNoInstanceHeader"},
		Cause:    "want 8443"},
	{Name: "a candidate's failure does not name its instance", Edits: []mutationtest.Edit{
		{File: "probe.go", From: "\treturn \" for instance \" + instance\n", To: "\treturn \"\"\n"}},
		CaughtBy: []string{"TestACandidateNotServedNamesItsInstance"},
		Cause:    "want it to name instance"},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
