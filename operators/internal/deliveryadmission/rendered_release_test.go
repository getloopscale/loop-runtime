// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// renderedDir holds what the API's renderer emits for each modality, checked
// against the renderer by TestCellDeliveryFixturesMatchTheRenderer in
// api/internal/manifests.
var renderedDir = filepath.Join("..", "..", "..", "api", "internal", "manifests", "testdata", "cell-delivery")

// splitDocuments splits a multi-document YAML file into its documents.
func splitDocuments(t *testing.T, data []byte) [][]byte {
	t.Helper()
	reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	var docs [][]byte
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return docs
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(bytes.TrimSpace(doc)) > 0 {
			docs = append(docs, doc)
		}
	}
}

// missingFields lists the paths of want that got lost or changed in got.
// Defaults the API server adds to got are not a loss.
func missingFields(want, got any, path string) []string {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return []string{path}
		}
		var lost []string
		for k, v := range w {
			lost = append(lost, missingFields(v, g[k], path+"."+k)...)
		}
		return lost
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return []string{path}
		}
		var lost []string
		for i := range w {
			lost = append(lost, missingFields(w[i], g[i], fmt.Sprintf("%s[%d]", path, i))...)
		}
		return lost
	case nil:
		return nil
	}
	if wn, ok := number(want); ok {
		if gn, ok := number(got); ok && wn == gn {
			return nil
		}
	}
	if fmt.Sprint(want) != fmt.Sprint(got) {
		return []string{fmt.Sprintf("%s=%v (stored %v)", path, want, got)}
	}
	return nil
}

// number reads a decoded JSON or YAML number, which one decoder gives as
// float64 and another as int64.
func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	}
	return 0, false
}

// The whole path a release takes on a cell, for every modality of the type
// matrix: the API's renderer output, prepared by the cell operator, written by
// the operator's identity under the registration the tenant controller wrote.
// Every object is admitted; the same object without preparation is refused for
// the missing environment UIDs.
func TestRenderedReleasesAreAdmittedAfterPreparation(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()

	fixtures, err := filepath.Glob(filepath.Join(renderedDir, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(fixtures) == 0 {
		t.Fatalf("no rendered fixture in %s", renderedDir)
	}
	sort.Strings(fixtures)
	for _, fixture := range fixtures {
		modality := strings.TrimSuffix(filepath.Base(fixture), ".yaml")
		t.Run(modality, func(t *testing.T) {
			reg := &loopruntimev1.EnvironmentRegistration{}
			raw, err := os.ReadFile(filepath.Join("testdata", "registrations", modality+".yaml"))
			if err != nil {
				t.Fatalf("the %s modality has no registration fixture: %v", modality, err)
			}
			if err := yaml.UnmarshalStrict(raw, reg); err != nil {
				t.Fatalf("decode the %s registration: %v", modality, err)
			}
			if len(reg.Spec.Namespaces) != 1 || reg.Spec.Namespaces[0].Role != loopruntimev1.NamespaceRoleApp {
				t.Fatalf("the %s registration authorizes %v, want one App namespace", modality, reg.Spec.Namespaces)
			}
			nsName := reg.Spec.Namespaces[0].Name
			ns := deliveryNamespace(nsName, reg.Spec.Identity.EnvironmentUID)
			mustCreate(t, c.registry, ns)
			reg.Spec.Namespaces[0].UID = string(ns.UID)
			expectAllowed(t, "tenant controller writes the "+modality+" registration", c.registry.Create(ctx, reg))
			p, err := reg.ParameterFor(nsName)
			if err != nil {
				t.Fatal(err)
			}
			expectAllowed(t, "tenant controller writes the parameter", c.registry.Create(ctx, p))
			c.awaitParameter(t, nsName, reg.Spec.Identity, reg.Spec.Epoch)

			data, err := os.ReadFile(fixture)
			if err != nil {
				t.Fatal(err)
			}
			docs := splitDocuments(t, data)
			if len(docs) == 0 {
				t.Fatalf("%s holds no object", fixture)
			}
			target := celldelivery.Target{Namespace: nsName, Identity: reg.Spec.Identity}
			for _, doc := range docs {
				bare, err := celldelivery.Prepare(doc, celldelivery.Target{Namespace: nsName, Identity: reg.Spec.Identity})
				if err != nil {
					t.Fatal(err)
				}
				what := bare.GetKind() + " " + bare.GetName()
				labels := bare.GetLabels()
				for _, k := range []string{celldelivery.TenantIDLabel, celldelivery.ProjectIDLabel, celldelivery.EnvironmentUIDLabel} {
					delete(labels, k)
				}
				bare.SetLabels(labels)
				expectPolicy(t, "operator writes the unprepared "+what, c.operator.Create(ctx, bare, client.DryRunAll), writesPolicy, "not labelled with the tenant, project and environment UIDs")

				prepared, err := celldelivery.Prepare(doc, target)
				if err != nil {
					t.Fatalf("prepare %s: %v", what, err)
				}
				admittedRoutes(t, what, prepared)
				// Strict field validation turns a field the CRD does not know into a
				// refusal instead of a warning and a silent prune.
				want := prepared.DeepCopy()
				expectAllowed(t, "operator writes the prepared "+what, c.operator.Create(ctx, prepared, client.FieldValidation("Strict")))
				stored := &unstructured.Unstructured{}
				stored.SetGroupVersionKind(want.GroupVersionKind())
				if err := c.admin.Get(ctx, client.ObjectKeyFromObject(want), stored); err != nil {
					t.Fatalf("read back %s: %v", what, err)
				}
				if lost := missingFields(want.Object["spec"], stored.Object["spec"], "spec"); len(lost) > 0 {
					t.Errorf("%s lost what the operator wrote: %v", what, lost)
				}
				refusedVariants(t, c, want)
			}
		})
	}
}

// refusedUnlistedSecrets writes copies of an admitted Certificate or IngressRoute whose
// Secret field names a Secret the registration does not list, and wants each refused. A
// certificate written to the namespace's registry token would let cert-manager overwrite it,
// and a route could serve another app's certificate: the registration lists the Secrets the
// API derived for the environment's own apps, and nothing else is named (#1884).
func refusedUnlistedSecrets(t *testing.T, c *cell, variant func(string, func(*unstructured.Unstructured)) *unstructured.Unstructured, field ...string) {
	t.Helper()
	const secretRule = "Certificates and routes name only the Secrets the environment's registration authorizes"
	for name, secret := range map[string]string{
		"the namespace's registry token": "tenant-registry-token",
		"another app's certificate":      "tls-shop-other",
	} {
		o := variant("-s", func(o *unstructured.Unstructured) {
			if err := unstructured.SetNestedField(o.Object, secret, field...); err != nil {
				t.Fatal(err)
			}
		})
		expectPolicy(t, "operator writes a copy of the "+o.GetKind()+" naming "+name, c.operator.Create(context.Background(), o, client.DryRunAll), writesPolicy, secretRule)
	}
}

// refusedVariants writes copies of an admitted object that would let a request reach another
// environment's app through the interceptor, and wants each refused by the writes policy.
func refusedVariants(t *testing.T, c *cell, want *unstructured.Unstructured) {
	t.Helper()
	ctx := context.Background()
	ns := want.GetNamespace()
	variant := func(suffix string, set func(o *unstructured.Unstructured)) *unstructured.Unstructured {
		o := want.DeepCopy()
		o.SetName(want.GetName() + suffix)
		o.SetResourceVersion("")
		set(o)
		return o
	}
	setRules := func(rules ...any) func(o *unstructured.Unstructured) {
		return func(o *unstructured.Unstructured) {
			if err := unstructured.SetNestedSlice(o.Object, rules, "spec", "rules"); err != nil {
				t.Fatal(err)
			}
		}
	}
	header := func(value any) map[string]any {
		h := map[string]any{"name": "X-LoopScale-Route"}
		if value != nil {
			h["value"] = value
		}
		return h
	}
	const routeRule = "one rule, the X-LoopScale-Route header with its own namespace and name"
	switch want.GetKind() {
	case "InterceptorRoute":
		own := ns + "/" + want.GetName() + "-v"
		for name, rules := range map[string][]any{
			"a host, which wins over every header route of it": {map[string]any{"hosts": []any{"shop.other-tenant.example.com"}, "headers": []any{header(own)}}},
			"the header of another environment's route":        {map[string]any{"headers": []any{header("loop-runtime-other-env/shop-api")}}},
			"the header with no value":                         {map[string]any{"headers": []any{header(nil)}}},
			"no header, which matches every request":           {map[string]any{"paths": []any{map[string]any{"value": "/"}}}},
			"a path beside the header":                         {map[string]any{"headers": []any{header(own)}, "paths": []any{map[string]any{"value": "/api"}}}},
			"a second rule":                                    {map[string]any{"headers": []any{header(own)}}, map[string]any{"headers": []any{header(own)}}},
		} {
			expectPolicy(t, "operator writes an InterceptorRoute with "+name, c.operator.Create(ctx, variant("-v", setRules(rules...))), writesPolicy, routeRule)
		}
		admitted := variant("-v", setRules(map[string]any{"headers": []any{header(own)}}))
		expectAllowed(t, "operator writes an InterceptorRoute with its own route header", c.operator.Create(ctx, admitted, client.DryRunAll))
	case "Service":
		refusedExternalNames(t, c, want)
	case "Middleware":
		if _, found, _ := unstructured.NestedStringMap(want.Object, "spec", "headers", "customRequestHeaders"); !found {
			return
		}
		foreign := variant("-x", func(o *unstructured.Unstructured) {
			if err := unstructured.SetNestedStringMap(o.Object, map[string]string{"X-LoopScale-Route": "loop-runtime-other-env/shop-api"}, "spec", "headers", "customRequestHeaders"); err != nil {
				t.Fatal(err)
			}
		})
		foreign.SetName("shop-foreign-route")
		expectPolicy(t, "operator writes a Middleware naming another environment's route", c.operator.Create(ctx, foreign), writesPolicy, "only with a route of its own namespace")
		silent := variant("-x", func(o *unstructured.Unstructured) {
			unstructured.RemoveNestedField(o.Object, "spec", "headers")
			if err := unstructured.SetNestedField(o.Object, int64(1024), "spec", "buffering", "maxRequestBodyBytes"); err != nil {
				t.Fatal(err)
			}
		})
		silent.SetName("shop-silent-route")
		expectPolicy(t, "operator writes a *-route Middleware without the route header", c.operator.Create(ctx, silent), writesPolicy, "a Middleware named *-route writes it")
	case "Certificate":
		refusedUnlistedSecrets(t, c, variant, "spec", "secretName")
	case "IngressRoute":
		routesOf, _, _ := unstructured.NestedSlice(want.Object, "spec", "routes")
		refusedHostsAndServices(t, c, variant, want)
		refusedEntryPoints(t, c, variant)
		refusedReferencesAcrossNamespaces(t, c, variant, want)
		if _, found, _ := unstructured.NestedString(want.Object, "spec", "tls", "secretName"); found {
			refusedUnlistedSecrets(t, c, variant, "spec", "tls", "secretName")
		}
		toInterceptor := false
		for _, r := range routesOf {
			services, _, _ := unstructured.NestedSlice(r.(map[string]any), "services")
			for _, svc := range services {
				if svc.(map[string]any)["name"] == "interceptor" {
					toInterceptor = true
				}
			}
		}
		if !toInterceptor {
			return
		}
		editMiddlewares := func(edit func([]any) []any) func(o *unstructured.Unstructured) {
			return func(o *unstructured.Unstructured) {
				rs, _, _ := unstructured.NestedSlice(o.Object, "spec", "routes")
				for i := range rs {
					r := rs[i].(map[string]any)
					mws, _, _ := unstructured.NestedSlice(r, "middlewares")
					r["middlewares"] = edit(mws)
				}
				if err := unstructured.SetNestedSlice(o.Object, rs, "spec", "routes"); err != nil {
					t.Fatal(err)
				}
			}
		}
		const ingressRule = "a route to the interceptor ends with its namespace's route header Middleware"
		expectPolicy(t, "operator writes a route to the interceptor without the route header Middleware",
			c.operator.Create(ctx, variant("-v", editMiddlewares(func(m []any) []any { return m[:len(m)-1] }))), writesPolicy, ingressRule)
		expectPolicy(t, "operator writes a route to the interceptor through another environment's route header Middleware",
			c.operator.Create(ctx, variant("-v", editMiddlewares(func(m []any) []any {
				return append(m[:len(m)-1:len(m)-1], map[string]any{"name": "shop-api-route", "namespace": "loop-runtime-other-env"})
			}))), writesPolicy, ingressRule)
		// Each rule alone: another environment's Middleware before the route header, and a route
		// header Middleware of the traefik namespace at the end.
		expectPolicy(t, "operator writes a route through another environment's Middleware before its route header",
			c.operator.Create(ctx, variant("-v", editMiddlewares(func(m []any) []any {
				return append(append(m[:len(m)-1:len(m)-1], map[string]any{"name": "tap", "namespace": "loop-runtime-other-env"}), m[len(m)-1])
			}))), writesPolicy, ingressRule)
		expectPolicy(t, "operator writes a route to the interceptor ending with a traefik namespace -route Middleware",
			c.operator.Create(ctx, variant("-v", editMiddlewares(func(m []any) []any {
				return append(m[:len(m)-1:len(m)-1], map[string]any{"name": "shared-route", "namespace": "traefik"})
			}))), writesPolicy, ingressRule)
		// An app's own Service may carry the KEDA proxy's name (project keda-add-ons, app
		// http-interceptor-proxy): it is no interceptor, and a route to it needs no route header.
		local := variant("-local", func(o *unstructured.Unstructured) {
			editMiddlewares(func(m []any) []any { return m[:len(m)-1] })(o)
			rs, _, _ := unstructured.NestedSlice(o.Object, "spec", "routes")
			for i := range rs {
				rs[i].(map[string]any)["services"] = []any{map[string]any{"name": "keda-add-ons-http-interceptor-proxy", "port": int64(8080)}}
			}
			if err := unstructured.SetNestedSlice(o.Object, rs, "spec", "routes"); err != nil {
				t.Fatal(err)
			}
		})
		expectAllowed(t, "operator writes a route to a Service of its own namespace named as the KEDA proxy", c.operator.Create(ctx, local, client.DryRunAll))
		// A route rendered before the interceptor Service leads to the keda Service itself, and
		// stays admitted until every environment is rendered again (#1324): as the API rendered
		// it, on create and on update of a stored route, and never without its route header.
		legacy := legacyInterceptorRoutes(t, ns)
		toKeda := func(o *unstructured.Unstructured) {
			rs, _, _ := unstructured.NestedSlice(o.Object, "spec", "routes")
			old := legacy()
			for i := range old {
				if i < len(rs) {
					old[i].(map[string]any)["match"] = rs[i].(map[string]any)["match"]
				}
			}
			if err := unstructured.SetNestedSlice(o.Object, old, "spec", "routes"); err != nil {
				t.Fatal(err)
			}
		}
		expectAllowed(t, "operator writes a route as rendered before the interceptor Service",
			c.operator.Create(ctx, variant("-legacy", toKeda), client.DryRunAll))
		stored := want.DeepCopy()
		if err := c.operator.Get(ctx, client.ObjectKeyFromObject(want), stored); err != nil {
			t.Fatal(err)
		}
		toKeda(stored)
		expectAllowed(t, "operator updates a stored route to the form rendered before the interceptor Service",
			c.operator.Update(ctx, stored, client.DryRunAll))
		expectPolicy(t, "operator writes a route to the keda Service without the route header Middleware",
			c.operator.Create(ctx, variant("-legacy", func(o *unstructured.Unstructured) {
				toKeda(o)
				editMiddlewares(func(m []any) []any { return m[:len(m)-1] })(o)
			})), writesPolicy, ingressRule)
		refusedPathsToTheInterceptor(t, c, ns, want.GetLabels())
	}
}

// legacyInterceptorRoutes returns a fresh copy, for each call, of the routes of
// testdata/legacy/interceptor-routes.yaml in namespace ns.
func legacyInterceptorRoutes(t *testing.T, ns string) func() []any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "legacy", "interceptor-routes.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.ReplaceAll(raw, []byte("NAMESPACE"), []byte(ns))
	return func() []any {
		var routes []any
		if err := yaml.Unmarshal(raw, &routes); err != nil {
			t.Fatal(err)
		}
		return routes
	}
}

// refusedExternalNames writes, beside a rendered Service, the Services that would make the cell's
// Traefik a proxy to a host of the tenant's choosing or pass for the interceptor or the paused
// responder, and wants each refused by the writes policy: an ExternalName Service is the
// interceptor Service, named interceptor and naming the KEDA HTTP interceptor, or the paused
// Service, named paused and naming the paused responder, and both are ExternalName. The
// rendered Services, the interceptor's among them, and the paused Service are the admitted side.
func refusedExternalNames(t *testing.T, c *cell, want *unstructured.Unstructured) {
	t.Helper()
	const rule = "A Service is ExternalName exactly when it is named interceptor or paused"
	external := func(name, host string) *unstructured.Unstructured {
		svc := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Service",
			"metadata": map[string]any{"namespace": want.GetNamespace(), "name": name},
			"spec": map[string]any{
				"type": "ExternalName", "externalName": host,
				"ports": []any{map[string]any{"port": int64(8080), "targetPort": int64(8080), "protocol": "TCP"}},
			},
		}}
		svc.SetLabels(want.GetLabels())
		return svc
	}
	const fqdn = "keda-add-ons-http-interceptor-proxy.keda.svc.cluster.local"
	const pausedFQDN = "loop-runtime-paused.loop-runtime-system.svc.cluster.local"
	// A render that holds the paused Service already wrote it as the operator; before the
	// render holds it, the operator writes it here.
	rendered := &corev1.Service{}
	switch err := c.operator.Get(context.Background(), client.ObjectKey{Namespace: want.GetNamespace(), Name: "paused"}, rendered); {
	case apierrors.IsNotFound(err):
		expectAllowed(t, "operator writes the paused Service", c.operator.Create(context.Background(), external("paused", pausedFQDN), client.DryRunAll))
	case err != nil:
		t.Fatal(err)
	}
	for what, svc := range map[string]*unstructured.Unstructured{
		"the paused Service naming a host outside the cell":            external("paused", "attacker.example.com"),
		"the paused Service naming the interceptor":                    external("paused", fqdn),
		"the interceptor Service naming the paused responder":          external("interceptor", pausedFQDN),
		"an ExternalName Service under another name to the responder":  external("loop-runtime-paused", pausedFQDN),
		"the interceptor Service naming a host outside the cell":       external("interceptor", "attacker.example.com"),
		"the interceptor Service naming another environment's app":     external("interceptor", "shop-api.loop-runtime-other-env.svc.cluster.local"),
		"the interceptor Service naming the interceptor without a dot": external("interceptor", "keda-add-ons-http-interceptor-proxy.keda"),
		"an ExternalName Service under another name":                   external("keda-proxy", fqdn),
		"an ExternalName Service named as the KEDA proxy":              external("keda-add-ons-http-interceptor-proxy", fqdn),
	} {
		expectPolicy(t, "operator writes "+what, c.operator.Create(context.Background(), svc), writesPolicy, rule)
	}
	selecting := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"namespace": want.GetNamespace(), "name": "interceptor"},
		"spec": map[string]any{
			"selector": map[string]any{"app": "shop-api"},
			"ports":    []any{map[string]any{"port": int64(8080), "targetPort": int64(8080), "protocol": "TCP"}},
		},
	}}
	selecting.SetLabels(want.GetLabels())
	expectPolicy(t, "operator writes an interceptor Service that selects pods", c.operator.Create(context.Background(), selecting), writesPolicy, rule)
	selecting.SetName("paused")
	expectPolicy(t, "operator writes a paused Service that selects pods", c.operator.Create(context.Background(), selecting), writesPolicy, rule)
}

// refusedHostsAndServices writes copies of an admitted IngressRoute whose routes claim a host the
// environment was not given or lead to another namespace's Service, and wants each refused by
// the writes policy. variant copies want under a new name and edits the copy.
func refusedHostsAndServices(t *testing.T, c *cell, variant func(string, func(*unstructured.Unstructured)) *unstructured.Unstructured, want *unstructured.Unstructured) {
	t.Helper()
	ctx := context.Background()
	routesOf, _, _ := unstructured.NestedSlice(want.Object, "spec", "routes")
	if len(routesOf) == 0 {
		t.Fatal("the admitted IngressRoute has no route")
	}
	own, _ := routesOf[0].(map[string]any)["match"].(string)
	editRoutes := func(edit func(r map[string]any)) func(o *unstructured.Unstructured) {
		return func(o *unstructured.Unstructured) {
			rs, _, _ := unstructured.NestedSlice(o.Object, "spec", "routes")
			for i := range rs {
				edit(rs[i].(map[string]any))
			}
			if err := unstructured.SetNestedSlice(o.Object, rs, "spec", "routes"); err != nil {
				t.Fatal(err)
			}
		}
	}
	const hostRule = "matches exactly Host(`<host>`) for a host of the environment's registration"
	for name, match := range map[string]string{
		"another tenant's host":            "Host(`shop.other-tenant.example.com`)",
		"HostRegexp":                       "HostRegexp(`.+`)",
		"HostSNI":                          "HostSNI(`*`)",
		"no host":                          "PathPrefix(`/`)",
		"its own host or another tenant's": own + " || Host(`shop.other-tenant.example.com`)",
		"its own host and a path":          own + " && PathPrefix(`/admin`)",
		"its own host with the backticks dropped": strings.ReplaceAll(own, "`", ""),
	} {
		expectPolicy(t, "operator writes an IngressRoute whose route matches "+name,
			c.operator.Create(ctx, variant("-h", editRoutes(func(r map[string]any) { r["match"] = match }))), writesPolicy, hostRule)
	}
	const serviceRule = "leads to Services of its own namespace or to the KEDA HTTP interceptor"
	for name, svc := range map[string]map[string]any{
		"the interceptor Service of another environment":    {"name": "interceptor", "namespace": "loop-runtime-other-env", "port": int64(8080)},
		"another environment's Service":                     {"name": "shop-api", "namespace": "loop-runtime-other-env", "port": int64(8080)},
		"another environment's TraefikService":              {"name": "shop-api", "namespace": "loop-runtime-other-env", "kind": "TraefikService"},
		"a Service named as the interceptor elsewhere":      {"name": "keda-add-ons-http-interceptor-proxy", "namespace": "loop-runtime-other-env", "port": int64(8080)},
		"a TraefikService in keda named as the interceptor": {"name": "keda-add-ons-http-interceptor-proxy", "namespace": "keda", "kind": "TraefikService"},
		"another Service of keda":                           {"name": "keda-operator-metrics-apiserver", "namespace": "keda", "port": int64(443)},
		// A name with a provider (name@provider) skips the namespace: Traefik resolves it in
		// that provider, another namespace's service included (kubernetes_http.go,
		// nameAndService, v3.8.2).
		"another environment's service by provider name": {"name": "loop-runtime-other-env-shop-api-8080@kubernetescrd", "kind": "TraefikService"},
		"an internal service by provider name":           {"name": "api@internal", "kind": "TraefikService"},
	} {
		// The route ends with its own route header Middleware, so the rule of the interceptor's
		// route holds and only this rule decides.
		expectPolicy(t, "operator writes an IngressRoute whose route leads to "+name,
			c.operator.Create(ctx, variant("-s", editRoutes(func(r map[string]any) {
				r["services"] = []any{svc}
				r["middlewares"] = []any{map[string]any{"name": want.GetName() + "-route"}}
			}))), writesPolicy, serviceRule)
	}
	// An empty namespace is the route's own: Traefik resolves it to the parent namespace
	// (namespaceOrParentNamespace).
	expectAllowed(t, "operator writes an IngressRoute whose route names its own Service with an empty namespace",
		c.operator.Create(ctx, variant("-e", editRoutes(func(r map[string]any) {
			r["services"] = []any{map[string]any{"name": "shop-api", "namespace": "", "port": int64(8080)}}
			r["middlewares"] = []any{map[string]any{"name": want.GetName() + "-route"}}
		})), client.DryRunAll))
	labels, ns := want.GetLabels(), want.GetNamespace()
	foreign := map[string]any{"name": "shop-api", "namespace": "loop-runtime-other-env", "port": int64(8080)}
	byProvider := map[string]any{"name": "loop-runtime-other-env-shop-api-8080@kubernetescrd", "kind": "TraefikService"}
	local := map[string]any{"name": "shop-api", "port": int64(8080)}
	const traefikServiceRule = "A TraefikService leads only to Services of its own namespace"
	for name, spec := range map[string]map[string]any{
		"weighted":                             {"weighted": map[string]any{"services": []any{local, foreign}}},
		"highestRandomWeight":                  {"highestRandomWeight": map[string]any{"services": []any{foreign}}},
		"mirroring":                            {"mirroring": foreign},
		"mirrors":                              {"mirroring": map[string]any{"name": "shop-api", "port": int64(8080), "mirrors": []any{foreign}}},
		"failover":                             {"failover": map[string]any{"service": foreign, "fallback": local, "errors": map[string]any{"status": []any{"500-599"}}}},
		"failover fallback":                    {"failover": map[string]any{"service": local, "fallback": foreign, "errors": map[string]any{"status": []any{"500-599"}}}},
		"weighted by provider name":            {"weighted": map[string]any{"services": []any{local, byProvider}}},
		"highestRandomWeight by provider name": {"highestRandomWeight": map[string]any{"services": []any{byProvider}}},
		"mirroring by provider name":           {"mirroring": byProvider},
		"mirrors by provider name":             {"mirroring": map[string]any{"name": "shop-api", "port": int64(8080), "mirrors": []any{byProvider}}},
		"failover by provider name":            {"failover": map[string]any{"service": byProvider, "fallback": local, "errors": map[string]any{"status": []any{"500-599"}}}},
		"failover fallback by provider name":   {"failover": map[string]any{"service": local, "fallback": byProvider, "errors": map[string]any{"status": []any{"500-599"}}}},
	} {
		ts := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "traefik.io/v1alpha1", "kind": "TraefikService",
			"metadata": map[string]any{"namespace": ns, "name": "to-other-env-" + strings.ReplaceAll(strings.ToLower(name), " ", "-")},
			"spec":     spec,
		}}
		ts.SetLabels(labels)
		expectPolicy(t, "operator writes a TraefikService whose "+name+" leads to another environment", c.operator.Create(ctx, ts), writesPolicy, traefikServiceRule)
	}
}

// refusedEntryPoints writes copies of an admitted IngressRoute that name no entry point, or one
// the cell does not serve tenant routes on, and wants each refused by the writes policy:
// Traefik attaches a route that names none to every entry point it has.
func refusedEntryPoints(t *testing.T, c *cell, variant func(string, func(*unstructured.Unstructured)) *unstructured.Unstructured) {
	t.Helper()
	ctx := context.Background()
	const entryPointRule = "An IngressRoute names its entry points: preview alone, or each one of web, websecure."
	for name, eps := range map[string][]any{
		"no entry point":           nil,
		"an empty list":            {},
		"an unknown entry point":   {"traefik"},
		"a known and an unknown":   {"websecure", "admin"},
		"preview and a public one": {"preview", "websecure"},
	} {
		expectPolicy(t, "operator writes an IngressRoute with "+name,
			c.operator.Create(ctx, variant("-p", func(o *unstructured.Unstructured) {
				if eps == nil {
					unstructured.RemoveNestedField(o.Object, "spec", "entryPoints")
					return
				}
				if err := unstructured.SetNestedSlice(o.Object, eps, "spec", "entryPoints"); err != nil {
					t.Fatal(err)
				}
			})), writesPolicy, entryPointRule)
	}
	refusedPreviewTwins(t, c, variant)
	expectAllowed(t, "operator writes an IngressRoute on websecure alone",
		c.operator.Create(ctx, variant("-p", func(o *unstructured.Unstructured) {
			if err := unstructured.SetNestedSlice(o.Object, []any{"websecure"}, "spec", "entryPoints"); err != nil {
				t.Fatal(err)
			}
		}), client.DryRunAll))
}

// refusedPreviewTwins writes the preview twin of an admitted IngressRoute, as the cell derives
// it for a candidate instance (#1967): on the preview entry point alone, each route's match its
// stable match with the instance header, hung from an ownership root. The twin is admitted,
// and each copy that breaks one of those is refused; so is the twin written by anyone but
// the cell operator.
func refusedPreviewTwins(t *testing.T, c *cell, variant func(string, func(*unstructured.Unstructured)) *unstructured.Unstructured) {
	t.Helper()
	ctx := context.Background()
	owner := []any{map[string]any{"apiVersion": "runtime.getloopscale.com/v1", "kind": "OwnershipRoot",
		"name": "shop-api-workload-r2", "uid": "0c000000-0000-4000-8000-0000000000aa", "controller": true, "blockOwnerDeletion": true}}
	twin := func(suffix string, edit func(o *unstructured.Unstructured, routes []any)) *unstructured.Unstructured {
		return variant(suffix, func(o *unstructured.Unstructured) {
			if err := unstructured.SetNestedSlice(o.Object, []any{cellapi.PreviewEntryPoint}, "spec", "entryPoints"); err != nil {
				t.Fatal(err)
			}
			if err := unstructured.SetNestedSlice(o.Object, owner, "metadata", "ownerReferences"); err != nil {
				t.Fatal(err)
			}
			routes, _, _ := unstructured.NestedSlice(o.Object, "spec", "routes")
			for i := range routes {
				r := routes[i].(map[string]any)
				r["match"] = r["match"].(string) + " && Header(`" + cellapi.InstanceHeader + "`, `0a1b2c3d`)"
			}
			if edit != nil {
				edit(o, routes)
			}
			if err := unstructured.SetNestedSlice(o.Object, routes, "spec", "routes"); err != nil {
				t.Fatal(err)
			}
		})
	}
	expectAllowed(t, "operator writes the preview twin of an IngressRoute", c.operator.Create(ctx, twin("-p", nil), client.DryRunAll))

	const hostRule = "a twin on preview adds && Header(`X-Loopscale-Instance`, `<instance id>`)"
	for name, match := range map[string]func(string) string{
		"no instance header":          func(own string) string { return own },
		"an instance ID of 7 digits":  func(own string) string { return own + " && Header(`X-Loopscale-Instance`, `0a1b2c3`)" },
		"an instance ID of 10 digits": func(own string) string { return own + " && Header(`X-Loopscale-Instance`, `000a1b2c3d`)" },
		"a second rule before the ID": func(own string) string {
			return own + " && Header(`X-Loopscale-Instance`, `0`) || Host(`shop.other-tenant.example.com`) && Header(`X-Loopscale-Instance`, `0a1b2c3d`)"
		},
		"an instance ID in upper case": func(own string) string { return own + " && Header(`X-Loopscale-Instance`, `0A1B2C3D`)" },
		"another header":               func(own string) string { return own + " && Header(`X-LoopScale-Route`, `0a1b2c3d`)" },
		"the header and a path": func(own string) string {
			return own + " && Header(`X-Loopscale-Instance`, `0a1b2c3d`) && PathPrefix(`/`)"
		},
		"another tenant's host": func(string) string {
			return "Host(`shop.other-tenant.example.com`) && Header(`X-Loopscale-Instance`, `0a1b2c3d`)"
		},
	} {
		expectPolicy(t, "operator writes a preview twin whose route matches with "+name,
			c.operator.Create(ctx, twin("-p", func(_ *unstructured.Unstructured, routes []any) {
				for i := range routes {
					r := routes[i].(map[string]any)
					own, _, _ := strings.Cut(r["match"].(string), " && ")
					r["match"] = match(own)
				}
			})), writesPolicy, hostRule)
	}
	const ownerRule = "An IngressRoute on preview is a twin the cell derives: its controller is an OwnershipRoot."
	for name, refs := range map[string][]any{
		"no owner":                 {},
		"an owner not controlling": {map[string]any{"apiVersion": "runtime.getloopscale.com/v1", "kind": "OwnershipRoot", "name": "shop-api-workload-r2", "uid": "0c000000-0000-4000-8000-0000000000aa"}},
		"a Deployment controlling": {map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "shop-api", "uid": "0c000000-0000-4000-8000-0000000000ab", "controller": true}},
	} {
		expectPolicy(t, "operator writes a preview twin with "+name,
			c.operator.Create(ctx, twin("-p", func(o *unstructured.Unstructured, _ []any) {
				if len(refs) == 0 {
					unstructured.RemoveNestedField(o.Object, "metadata", "ownerReferences")
					return
				}
				if err := unstructured.SetNestedSlice(o.Object, refs, "metadata", "ownerReferences"); err != nil {
					t.Fatal(err)
				}
			})), writesPolicy, ownerRule)
	}
	expectPolicy(t, "the cluster admin writes a preview twin", c.admin.Create(ctx, twin("-p", nil), client.DryRunAll),
		previewPolicy, "Only the cell operator routes on the preview entry point.")
}

// refusedPathsToTheInterceptor writes, in namespace ns and with the labels of a rendered object,
// every TraefikService and Middleware that would lead a request to the interceptor without
// passing the route header Middleware, and wants each refused by the writes policy.
func refusedPathsToTheInterceptor(t *testing.T, c *cell, ns string, labels map[string]string) {
	t.Helper()
	// The namespace's interceptor Service, and the keda Service that routes rendered before it
	// name (#1324): both are the interceptor.
	for _, interceptor := range []map[string]any{
		{"name": "interceptor", "port": int64(8080)},
		{"name": "keda-add-ons-http-interceptor-proxy", "namespace": "keda", "port": int64(8080)},
	} {
		refusedPathsTo(t, c, ns, labels, interceptor)
	}
}

func refusedPathsTo(t *testing.T, c *cell, ns string, labels map[string]string, interceptor map[string]any) {
	t.Helper()
	local := map[string]any{"name": "shop-api", "port": int64(8080)}
	const rule = "Only an IngressRoute route leads to the KEDA HTTP interceptor or the interceptor Service"
	for name, spec := range map[string]map[string]any{
		"weighted":            {"weighted": map[string]any{"services": []any{local, interceptor}}},
		"highestRandomWeight": {"highestRandomWeight": map[string]any{"services": []any{interceptor}}},
		"mirroring":           {"mirroring": interceptor},
		"mirrors":             {"mirroring": map[string]any{"name": "shop-api", "port": int64(8080), "mirrors": []any{interceptor}}},
		"failover":            {"failover": map[string]any{"service": interceptor, "fallback": local, "errors": map[string]any{"status": []any{"500-599"}}}},
		"failover fallback":   {"failover": map[string]any{"service": local, "fallback": interceptor, "errors": map[string]any{"status": []any{"500-599"}}}},
	} {
		ts := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "traefik.io/v1alpha1", "kind": "TraefikService",
			"metadata": map[string]any{"namespace": ns, "name": "to-interceptor-" + strings.ReplaceAll(strings.ToLower(name), " ", "-")},
			"spec":     spec,
		}}
		ts.SetLabels(labels)
		expectPolicy(t, "operator writes a TraefikService whose "+name+" leads to the interceptor", c.operator.Create(context.Background(), ts), writesPolicy, rule)
	}
	for name, spec := range map[string]map[string]any{
		"errors":       {"errors": map[string]any{"status": []any{"500-599"}, "service": interceptor, "query": "/"}},
		"tap request":  {"tap": map[string]any{"request": map[string]any{"service": interceptor}}},
		"tap response": {"tap": map[string]any{"response": map[string]any{"service": interceptor}}},
	} {
		mw := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
			"metadata": map[string]any{"namespace": ns, "name": "to-interceptor-" + strings.ReplaceAll(name, " ", "-")},
			"spec":     spec,
		}}
		mw.SetLabels(labels)
		expectPolicy(t, "operator writes a Middleware whose "+name+" leads to the interceptor", c.operator.Create(context.Background(), mw), writesPolicy, rule)
	}
	weighted := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "TraefikService",
		"metadata": map[string]any{"namespace": ns, "name": "weighted-local"},
		"spec":     map[string]any{"weighted": map[string]any{"services": []any{local}}},
	}}
	weighted.SetLabels(labels)
	expectAllowed(t, "operator writes a TraefikService of its own Services", c.operator.Create(context.Background(), weighted, client.DryRunAll))
	empty := weighted.DeepCopy()
	empty.SetName("weighted-empty-namespace")
	if err := unstructured.SetNestedSlice(empty.Object, []any{map[string]any{"name": "shop-api", "namespace": "", "port": int64(8080)}}, "spec", "weighted", "services"); err != nil {
		t.Fatal(err)
	}
	expectAllowed(t, "operator writes a TraefikService of its own Service with an empty namespace", c.operator.Create(context.Background(), empty, client.DryRunAll))
}

// admittedRoutes checks a prepared object against the barrier's admission check of the routes:
// every rendered route leads only where an environment's routes may lead.
func admittedRoutes(t *testing.T, what string, prepared *unstructured.Unstructured) {
	t.Helper()
	gvk := prepared.GroupVersionKind()
	if gvk.Group != routes.Group {
		return
	}
	raw, err := json.Marshal(prepared.Object)
	if err != nil {
		t.Fatal(err)
	}
	resource := metav1.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: strings.ToLower(gvk.Kind) + "s"}
	refs, err := routes.References(resource, raw)
	if err != nil {
		t.Fatalf("read the routes of %s: %v", what, err)
	}
	a := barrier.Attempt{Writer: "loop-runtime-operator", Verb: barrier.VerbCreate, Group: gvk.Group, Version: gvk.Version,
		Resource: resource.Resource, Namespace: prepared.GetNamespace(), Name: prepared.GetName(), Routes: refs}
	if err := roots.Admissible(barrier.Record{}, a); err != nil {
		t.Errorf("the barrier refuses the rendered %s: %v", what, err)
	}
}

// refusedReferencesAcrossNamespaces writes, with the labels of a rendered IngressRoute, routes
// and Middlewares that would reach another namespace's Middleware or Service: a route
// Middleware named with a provider (name@provider, which Traefik resolves past the namespace
// field), and the services of errors and tap and the Middlewares of chain in another namespace
// or named with a provider. Each is refused by the writes policy, and the same Middlewares in
// their own namespace are admitted.
func refusedReferencesAcrossNamespaces(t *testing.T, c *cell, variant func(string, func(*unstructured.Unstructured)) *unstructured.Unstructured, want *unstructured.Unstructured) {
	t.Helper()
	ctx := context.Background()
	const routeRule = "An IngressRoute takes Middlewares of its own namespace or traefik"
	expectPolicy(t, "operator writes an IngressRoute whose route takes another environment's Middleware by provider name",
		c.operator.Create(ctx, variant("-m", func(o *unstructured.Unstructured) {
			rs, _, _ := unstructured.NestedSlice(o.Object, "spec", "routes")
			for i := range rs {
				r := rs[i].(map[string]any)
				mws, _, _ := unstructured.NestedSlice(r, "middlewares")
				r["middlewares"] = append([]any{map[string]any{"name": "loop-runtime-other-env-basic-auth@kubernetescrd"}}, mws...)
			}
			if err := unstructured.SetNestedSlice(o.Object, rs, "spec", "routes"); err != nil {
				t.Fatal(err)
			}
		})), writesPolicy, routeRule)
	// An empty namespace is the route's own (Traefik's namespaceOrParentNamespace), for the
	// route header Middleware that ends a route to the interceptor too.
	expectAllowed(t, "operator writes a route to the interceptor whose route header Middleware has an empty namespace",
		c.operator.Create(ctx, variant("-h", func(o *unstructured.Unstructured) {
			rs, _, _ := unstructured.NestedSlice(o.Object, "spec", "routes")
			for i := range rs {
				r := rs[i].(map[string]any)
				r["services"] = []any{map[string]any{"name": "interceptor", "port": int64(8080)}}
				r["middlewares"] = []any{map[string]any{"name": want.GetName() + "-route", "namespace": ""}}
			}
			if err := unstructured.SetNestedSlice(o.Object, rs, "spec", "routes"); err != nil {
				t.Fatal(err)
			}
		}), client.DryRunAll))

	labels, ns := want.GetLabels(), want.GetNamespace()
	foreign := map[string]any{"name": "shop-api", "namespace": "loop-runtime-other-env", "port": int64(8080)}
	byProvider := map[string]any{"name": "loop-runtime-other-env-shop-api-8080@kubernetescrd", "kind": "TraefikService"}
	local := map[string]any{"name": "shop-api", "port": int64(8080)}
	errorsOf := func(svc map[string]any) map[string]any {
		return map[string]any{"errors": map[string]any{"status": []any{"500-599"}, "service": svc, "query": "/"}}
	}
	const middlewareRule = "A Middleware leads only to Services of its own namespace and to Middlewares of its own namespace or traefik"
	refused := map[string]map[string]any{
		"errors to another environment's Service":   errorsOf(foreign),
		"errors to a service by provider name":      errorsOf(byProvider),
		"tap request to another environment":        {"tap": map[string]any{"request": map[string]any{"service": foreign}}},
		"tap request to a service by provider":      {"tap": map[string]any{"request": map[string]any{"service": byProvider}}},
		"tap response to another environment":       {"tap": map[string]any{"response": map[string]any{"service": foreign}}},
		"tap response to a service by provider":     {"tap": map[string]any{"response": map[string]any{"service": byProvider}}},
		"chain of another environment's Middleware": {"chain": map[string]any{"middlewares": []any{map[string]any{"name": "basic-auth", "namespace": "loop-runtime-other-env"}}}},
		"chain of a Middleware by provider name":    {"chain": map[string]any{"middlewares": []any{map[string]any{"name": "loop-runtime-other-env-basic-auth@kubernetescrd"}}}},
	}
	for name, spec := range refused {
		mw := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
			"metadata": map[string]any{"namespace": ns, "name": "across-" + strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(name, "'", ""), " ", "-"))},
			"spec":     spec,
		}}
		mw.SetLabels(labels)
		expectPolicy(t, "operator writes a Middleware whose "+name, c.operator.Create(ctx, mw), writesPolicy, middlewareRule)
	}
	for name, spec := range map[string]map[string]any{
		"errors to its own Service":       errorsOf(local),
		"tap request to its own Service":  {"tap": map[string]any{"request": map[string]any{"service": local}}},
		"tap response to its own Service": {"tap": map[string]any{"response": map[string]any{"service": local}}},
		"chain of a traefik Middleware":   {"chain": map[string]any{"middlewares": []any{map[string]any{"name": "shared", "namespace": "traefik"}}}},
		"chain of its own Middleware":     {"chain": map[string]any{"middlewares": []any{map[string]any{"name": "basic-auth"}}}},
	} {
		mw := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
			"metadata": map[string]any{"namespace": ns, "name": "local-" + strings.ToLower(strings.ReplaceAll(name, " ", "-"))},
			"spec":     spec,
		}}
		mw.SetLabels(labels)
		expectAllowed(t, "operator writes a Middleware whose "+name, c.operator.Create(ctx, mw, client.DryRunAll))
	}
}
