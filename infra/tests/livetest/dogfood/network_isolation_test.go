// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// The three policies the environment operator puts in a tenant namespace, as a staging cell
// answered them on 2026-12-17 (the database address replaced by a documentation one).
const tenantNamespacePolicies = `{"items":[
 {"spec":{"podSelector":{},"policyTypes":["Egress"],"egress":[
   {"ports":[{"port":53,"protocol":"UDP"},{"port":53,"protocol":"TCP"}],"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}}}]},
   {"to":[{"podSelector":{}}]},
   {"ports":[{"port":443,"protocol":"TCP"}],"to":[{"ipBlock":{"cidr":"0.0.0.0/0","except":["10.0.0.0/8"]}}]},
   {"ports":[{"port":5432,"protocol":"TCP"}],"to":[{"ipBlock":{"cidr":"203.0.113.10/32"}}]}]}},
 {"spec":{"podSelector":{},"policyTypes":["Ingress"],"ingress":[{"from":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"traefik"}}}]}]}},
 {"spec":{"podSelector":{},"policyTypes":["Ingress","Egress"]}}
]}`

func TestReadNamespacePolicies_SeesTheDefaultDenyAndTraefikAsTheOnlySource(t *testing.T) {
	kubectl := func(_ context.Context, args ...string) (string, error) {
		if got := strings.Join(args, " "); got != "--context cell-1 -n ns-a get networkpolicies -o json" {
			t.Fatalf("kubectl ran with %q", got)
		}
		return tenantNamespacePolicies, nil
	}

	got, err := ReadNamespacePolicies(context.Background(), kubectl, "cell-1", "ns-a")

	if err != nil {
		t.Fatal(err)
	}
	want := NamespacePolicies{DenyAll: true, IngressFrom: []string{"namespace traefik"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ReadNamespacePolicies = %+v, want %+v", got, want)
	}
}

func TestReadNamespacePolicies_NamesEverySourceThatWidensIngress(t *testing.T) {
	widened := `{"items":[
	 {"spec":{"podSelector":{},"policyTypes":["Ingress"],"ingress":[
	   {"from":[{"namespaceSelector":{}}]},
	   {"from":[{"namespaceSelector":{"matchLabels":{"tenant":"b"}}}]},
	   {"from":[{"podSelector":{"matchLabels":{"app":"x"}}}]},
	   {"from":[{"ipBlock":{"cidr":"10.0.0.0/8"}}]},
	   {"ports":[{"port":3000}]}]}}
	]}`
	kubectl := func(context.Context, ...string) (string, error) { return widened, nil }

	got, err := ReadNamespacePolicies(context.Background(), kubectl, "cell-0", "ns-a")

	if err != nil {
		t.Fatal(err)
	}
	if got.DenyAll {
		t.Error("DenyAll is true although no policy denies both directions with no rule")
	}
	want := []string{"any namespace", "any source", "ipBlock 10.0.0.0/8", "this namespace"}
	if !reflect.DeepEqual(got.IngressFrom, want) {
		t.Errorf("IngressFrom = %v, want %v", got.IngressFrom, want)
	}
}

func TestReadNamespacePolicies_FailsOnAnAnswerThatIsNotJSON(t *testing.T) {
	kubectl := func(context.Context, ...string) (string, error) { return "No resources found", nil }

	if _, err := ReadNamespacePolicies(context.Background(), kubectl, "cell-0", "ns-a"); err == nil {
		t.Fatal("no error for an answer that is not JSON")
	}
}

func TestInClusterAddresses_ReadsThePodsAndTheStableServiceFromTheCellThatRunsThem(t *testing.T) {
	var calls []string
	kubectl := func(_ context.Context, args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		switch {
		case args[1] == "cell-0":
			return "", nil // no pod there
		case args[5] == "pods":
			return "100.64.1.177 100.64.1.179", nil
		default:
			return "10.100.7.62", nil
		}
	}

	got, err := InClusterAddresses(context.Background(), kubectl, []string{"cell-0", "cell-1"}, "ns-b", "probe-app")

	if err != nil {
		t.Fatal(err)
	}
	want := AppAddresses{Cell: "cell-1", Namespace: "ns-b", PodIPs: []string{"100.64.1.177", "100.64.1.179"}, Service: "probe-app-stable", ServiceIP: "10.100.7.62"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("InClusterAddresses = %+v, want %+v", got, want)
	}
	if got.ServiceDNSName() != "probe-app-stable.ns-b.svc.cluster.local" {
		t.Errorf("ServiceDNSName = %s", got.ServiceDNSName())
	}
	wantPods := "--context cell-1 -n ns-b get pods -l app=probe-app --field-selector=status.phase=Running -o jsonpath={.items[*].status.podIP}"
	if calls[1] != wantPods {
		t.Errorf("kubectl ran with %q, want %q", calls[1], wantPods)
	}
}

func TestInClusterAddresses_FailsWhenNoCellRunsTheApp(t *testing.T) {
	kubectl := func(context.Context, ...string) (string, error) { return "", errors.New("not found") }

	if _, err := InClusterAddresses(context.Background(), kubectl, []string{"cell-0"}, "ns-b", "r"); err == nil {
		t.Fatal("no error although no cell runs the app")
	}
	if _, err := InClusterAddresses(context.Background(), kubectl, nil, "ns-b", "r"); err == nil || !strings.Contains(err.Error(), CellContextsEnv) {
		t.Fatalf("err = %v, want it to name %s when no cell context is configured", err, CellContextsEnv)
	}
}

func TestInClusterAddresses_RefusesAServiceWithNoClusterIP(t *testing.T) {
	kubectl := func(_ context.Context, args ...string) (string, error) {
		if args[5] == "pods" {
			return "100.64.1.177", nil
		}
		return "None", nil
	}

	if _, err := InClusterAddresses(context.Background(), kubectl, []string{"cell-0"}, "ns-b", "r"); err == nil {
		t.Fatal("no error for a headless service")
	}
}
