// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// releaseOperatorUser is the release operator's --operator, the identity the chart runs it as.
var releaseOperatorUser = "--operator=system:serviceaccount:loop-runtime-system:" + celltest.OperatorSA

func TestLoadConfigReadsTheReleaseOperatorsSettings(t *testing.T) {
	cfg, err := loadConfig([]string{"--controller=release-operator", releaseOperatorUser, "--startup-namespaces=cert-manager,cosign-system"})
	if err != nil {
		t.Fatalf("loadConfig = %v", err)
	}
	if cfg.platformNamespace != "loop-runtime-system" || !slices.Equal(cfg.startupNS, []string{"cert-manager", "cosign-system"}) {
		t.Fatalf("platform namespace %q, startup namespaces %q", cfg.platformNamespace, cfg.startupNS)
	}
	subject, err := operatorSubject(cfg.operator)
	if err != nil || subject != (rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: "loop-runtime-system", Name: celltest.OperatorSA}) {
		t.Fatalf("operator subject %+v (%v), want ServiceAccount loop-runtime-system/%s", subject, err, celltest.OperatorSA)
	}
	for name, args := range map[string][]string{
		"no namespace":            {releaseOperatorUser, "--platform-namespace="},
		"no time bound":           {releaseOperatorUser, "--request-timeout=0s"},
		"no operator":             {},
		"operator not an account": {"--operator=effects-operator"},
		"operator with no name":   {"--operator=system:serviceaccount:loop-runtime-system:"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadConfig(append([]string{"--controller=release-operator"}, args...)); !errors.Is(err, errInvalidSetting) {
				t.Fatalf("loadConfig = %v, want an invalid setting", err)
			}
		})
	}
}

// The release operator elects on a Lease of its own, apart from the delivery agent's, and gives
// it up when it stops.
func TestReleaseOperatorElectsOnItsOwnLease(t *testing.T) {
	cfg, err := loadConfig([]string{"--controller=release-operator", releaseOperatorUser})
	if err != nil {
		t.Fatal(err)
	}
	opts := releaseOperatorOptions(cfg, nil)
	if !opts.LeaderElection || opts.LeaderElectionID != ReleaseOperatorLeaseName || ReleaseOperatorLeaseName == LeaseName ||
		opts.LeaderElectionNamespace != cfg.platformNamespace || !opts.LeaderElectionReleaseOnCancel {
		t.Fatalf("election %v on %s/%s, release on cancel %v; want an election on %s/%s that releases the lease",
			opts.LeaderElection, opts.LeaderElectionNamespace, opts.LeaderElectionID, opts.LeaderElectionReleaseOnCancel, cfg.platformNamespace, ReleaseOperatorLeaseName)
	}
}

// The chart runs the release operator only beside the barrier, as the identity the barrier
// fences, with the barrier server's startup namespaces.
func TestChartRunsTheReleaseOperatorBehindTheBarrier(t *testing.T) {
	chart := filepath.Join(celltest.ChartsDir(), "loop-runtime-admission-policies")
	// A working copy, so a mutant's chart is the one rendered.
	working := celltest.ChartWorkingCopy(t, chart)
	out, err := exec.Command("helm", "template", "admission-policies", working, "--namespace", "loop-runtime-system", //nolint:gosec // G204: helm on PATH, run by a test on a chart of this repository
		"--set", "cellDelivery.operator.enabled=true", "--set", "cellDelivery.operator.image.tag=test").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "needs cellBarrier.enabled") {
		t.Fatalf("helm template with the release operator and no barrier = %v, want it refused: %s", err, out)
	}
	objs := celltest.HelmTemplate(t, "admission-policies", chart, "--namespace", "loop-runtime-system",
		"--set", "cellDelivery.operator.enabled=true", "--set", "cellDelivery.operator.image.tag=test",
		"--set", "cellBarrier.enabled=true", "--set", "cellBarrier.image.tag=test")
	args := map[string][]string{}
	var serviceAccount string
	for _, o := range objs {
		if o.GetKind() != "Deployment" {
			continue
		}
		containers, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "containers")
		if len(containers) == 0 {
			continue
		}
		args[o.GetName()] = stringsOf(containers[0].(map[string]any)["args"])
		if o.GetName() == "loop-runtime-release-operator" {
			serviceAccount, _, _ = unstructured.NestedString(o.Object, "spec", "template", "spec", "serviceAccountName")
		}
	}
	op, ok := args["loop-runtime-release-operator"]
	if !ok {
		t.Fatalf("no release operator Deployment among %v", keys(args))
	}
	// The release operator proves a candidate server through its twin on the routers' preview
	// entry point: with no port, no twin is derived and a second deploy never proves (#1967).
	if !slices.Contains(op, "--router-preview-port=9002") || !slices.Contains(op, "--router-preview-tls-option=preview") {
		t.Fatalf("the release operator runs with %q, want the routers' preview port 9002 and TLSOption preview", op)
	}
	// The two arguments are the flags the binary reads, loaded on their own over a fixed
	// release operator, so this holds the preview settings alone and a defect of another
	// argument (the identity, the controller) fails the assertion that tests it.
	preview := slices.DeleteFunc(slices.Clone(op), func(a string) bool { return !strings.HasPrefix(a, "--router-preview-") })
	cfg, err := loadConfig(append(preview, "--controller="+ControllerReleaseOperator, "--operator=system:serviceaccount:loop-runtime-system:"+celltest.OperatorSA))
	if err != nil || cfg.routerPreviewPort != "9002" || cfg.routerPreviewTLSOption != "preview" {
		t.Fatalf("the chart's preview arguments %q load as port %q and TLSOption %q (%v), want 9002 and preview", preview, cfg.routerPreviewPort, cfg.routerPreviewTLSOption, err)
	}
	if serviceAccount != celltest.OperatorSA || !slices.Contains(op, "--controller="+ControllerReleaseOperator) {
		t.Fatalf("the release operator runs as %q with %q, want %s and --controller=%s", serviceAccount, op, celltest.OperatorSA, ControllerReleaseOperator)
	}
	startup := func(a []string) string {
		for _, s := range a {
			if v, ok := strings.CutPrefix(s, "--startup-namespaces="); ok {
				return v
			}
		}
		return ""
	}
	if b := startup(args["loop-runtime-barrier"]); b == "" || startup(op) != b {
		t.Fatalf("the release operator's startup namespaces %q, the barrier server's %q: they must be the same list", startup(op), b)
	}
	// The holds bind the identity the barrier fences: the release operator's --operator is
	// the barrier server's, and the ServiceAccount the operator runs as.
	operator := func(a []string) string {
		for _, s := range a {
			if v, ok := strings.CutPrefix(s, "--operator="); ok {
				return v
			}
		}
		return ""
	}
	if b := operator(args["loop-runtime-barrier"]); b == "" || operator(op) != b || b != "system:serviceaccount:loop-runtime-system:"+serviceAccount {
		t.Fatalf("the release operator's --operator %q, the barrier server's %q, its ServiceAccount %q: they must name the same identity", operator(op), b, serviceAccount)
	}
}

// Each replica that acquires the release operator's Lease raises the leader generation before
// its reconciler runs, and the next one gets a higher generation, also once the Lease was
// deleted and created again.
func TestEachLeaderOfTheReleaseOperatorRaisesTheGeneration(t *testing.T) {
	cell := celltest.Start(t)
	ctx := context.Background()
	cfg := config{
		controller: ControllerReleaseOperator, platformNamespace: celltest.PlatformNamespace, startupNS: []string{"cert-manager"},
		requestTimeout: 10 * time.Second, healthProbeAddr: "0", metricsAddr: "0",
		routerNamespace: "traefik", routerSelector: "app.kubernetes.io/name=traefik", routerPort: "8443", routeProbeAnswers: 3,
		routerPreviewPort: "9002", routerPreviewTLSOption: "preview",
		operator: "system:serviceaccount:" + celltest.PlatformNamespace + ":" + celltest.OperatorSA,
	}
	// lead runs one replica's manager as the binary builds it, as the operator's
	// ServiceAccount, until its reconciler is registered, and stops it.
	lead := func(what string) int64 {
		t.Helper()
		restCfg := cell.ConfigAs(celltest.ServiceAccount(celltest.OperatorSA))
		opts := releaseOperatorOptions(cfg, cell.Scheme)
		// The replicas of this test share one process, where controller-runtime refuses a
		// second controller of the same name; a cell runs one replica per process.
		skip := true
		opts.Controller.SkipNameValidation = &skip
		mgr, err := ctrl.NewManager(restCfg, opts)
		if err != nil {
			t.Fatal(err)
		}
		started := make(chan *releaseapply.Applier, 1)
		if err := addReleaseOperator(mgr, cfg, restCfg, logr.Discard(), func(a *releaseapply.Applier) { started <- a }); err != nil {
			t.Fatal(err)
		}
		mctx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- mgr.Start(mctx) }()
		var applier *releaseapply.Applier
		select {
		case applier = <-started:
		case err := <-done:
			cancel()
			t.Fatalf("%s: the manager stopped before it led: %v", what, err)
		case <-time.After(60 * time.Second):
			cancel()
			t.Fatalf("%s: no reconciler registered within 60s", what)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("%s: the manager stopped with %v", what, err)
		}
		// The leader proves the routes of its servers through the routers the flags name.
		prover, ok := applier.Routes.(releaseapply.RouterProver)
		if !ok {
			t.Fatalf("%s: the release operator proves no route: Routes is %T", what, applier.Routes)
		}
		if p, ok := prover.Routers.(routes.Prober); !ok || p.Namespace != cfg.routerNamespace || p.Selector != cfg.routerSelector ||
			p.Port != cfg.routerPort || p.Consecutive != cfg.routeProbeAnswers || p.Kube == nil || p.Config == nil {
			t.Fatalf("%s: the route probe %+v, want the routers of the flags", what, prover.Routers)
		}
		// A router list that never answers holds the release's worker no longer than a write.
		if rc, ok := prover.Routers.(routes.Prober).Kube.CoreV1().RESTClient().(*rest.RESTClient); !ok || rc.Client.Timeout != cfg.requestTimeout {
			t.Fatalf("%s: the route probe's requests are not bounded by --request-timeout %s", what, cfg.requestTimeout)
		}
		// The unused roots are retired once the same routers serve the confirmed revision's
		// routes, and each root's dependents are listed before it is deleted: without either,
		// the cell never retires a replaced instance.
		if p, ok := applier.RouteConvergence.(routes.Prober); !ok || p.Namespace != cfg.routerNamespace || p.Selector != cfg.routerSelector ||
			p.Port != cfg.routerPort || p.Consecutive != cfg.routeProbeAnswers || p.Kube == nil || p.Config == nil {
			t.Fatalf("%s: the retirement asks %T %+v, want the route probe's routers", what, applier.RouteConvergence, applier.RouteConvergence)
		}
		if v, ok := applier.Dependents.(*barrier.Verifier); !ok || v.Client == nil || v.Discovery == nil || v.Dynamic == nil {
			t.Fatalf("%s: the retirement lists the dependents of a root with %T %+v, want a barrier.Verifier", what, applier.Dependents, applier.Dependents)
		}
		// A candidate server is proven through its twin on the routers' preview entry point,
		// whose TLS names the flags' TLSOption in the routers' namespace (#1967).
		if applier.PreviewPort != cfg.routerPreviewPort || applier.PreviewTLSOption != cfg.routerPreviewTLSOption || applier.RouterNamespace != cfg.routerNamespace {
			t.Fatalf("%s: the applier derives twins on port %q with TLSOption %s/%s, want the flags' %q and %s/%s", what,
				applier.PreviewPort, applier.RouterNamespace, applier.PreviewTLSOption, cfg.routerPreviewPort, cfg.routerNamespace, cfg.routerPreviewTLSOption)
		}
		// The holds bind the identity the operator runs as.
		if want := (rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: celltest.PlatformNamespace, Name: celltest.OperatorSA}); applier.Operator != want {
			t.Fatalf("%s: the applier holds namespaces for %+v, want %+v", what, applier.Operator, want)
		}
		return applier.Generation
	}
	stored := func() string {
		cm := &corev1.ConfigMap{}
		if err := cell.Admin.Get(ctx, client.ObjectKey{Namespace: celltest.PlatformNamespace, Name: barrier.LeaderGenerationName}, cm); err != nil {
			t.Fatal(err)
		}
		return cm.Data["generation"]
	}
	if g := lead("the first leader"); g != 1 {
		t.Fatalf("the first leader's generation is %d, want 1", g)
	}
	if g := lead("the second leader"); g != 2 {
		t.Fatalf("the second leader's generation is %d, want 2", g)
	}
	lease := &coordinationv1.Lease{}
	if err := cell.Admin.Get(ctx, client.ObjectKey{Namespace: celltest.PlatformNamespace, Name: ReleaseOperatorLeaseName}, lease); err != nil {
		t.Fatalf("the release operator's Lease: %v", err)
	}
	if err := cell.Admin.Delete(ctx, lease); err != nil {
		t.Fatal(err)
	}
	if g := lead("the leader after the Lease was created again"); g != 3 {
		t.Fatalf("the leader after the Lease was created again has generation %d, want 3: the Lease's transitions start again, the generation does not", g)
	}
	if got := stored(); got != "3" {
		t.Fatalf("the stored leader generation is %q, want 3", got)
	}
}

func keys(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func stringsOf(v any) []string {
	items, _ := v.([]any)
	out := make([]string, 0, len(items))
	for _, i := range items {
		if s, ok := i.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
