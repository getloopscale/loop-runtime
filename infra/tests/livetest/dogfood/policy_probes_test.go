// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"strconv"
	"strings"
	"testing"
)

const probePolicies = `{"items":[
 {"metadata":{"namespace":"loop-runtime-system","name":"tenant-operator"},"spec":{"podSelector":{"matchLabels":{"app.kubernetes.io/name":"tenant-operator"}},"policyTypes":["Ingress","Egress"],"ingress":[{"from":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"monitoring"}}}]}]}},
 {"metadata":{"namespace":"loop-runtime-system","name":"egress-only"},"spec":{"podSelector":{},"policyTypes":["Egress"]}},
 {"metadata":{"namespace":"tenant-a","name":"deny-all"},"spec":{"podSelector":{},"policyTypes":["Ingress","Egress"]}},
 {"metadata":{"namespace":"tenant-a","name":"allow-ingress-traefik"},"spec":{"podSelector":{}}}
]}`

func pod(namespace, name, labels, probe, ready string, restarts int, extra string) string {
	return `{"metadata":{"namespace":"` + namespace + `","name":"` + name + `","labels":{` + labels + `}},` +
		`"spec":{` + extra + `"containers":[{"name":"c"` + probe + `}]},` +
		`"status":{"phase":"Running","conditions":[{"type":"Ready","status":"` + ready + `"}],"containerStatuses":[{"name":"c","restartCount":` + strconv.Itoa(restarts) + `}]}}`
}

const (
	httpProbe = `,"readinessProbe":{"httpGet":{"path":"/readyz","port":8081}}`
	tcpProbe  = `,"livenessProbe":{"tcpSocket":{"port":3000}}`
	execProbe = `,"livenessProbe":{"exec":{"command":["true"]}}`
)

func TestProbedPodsUnderPolicy_ListsThePodsAnIngressPolicySelectsAndTheKubeletProbes(t *testing.T) {
	pods := `{"items":[` + strings.Join([]string{
		pod("loop-runtime-system", "tenant-operator-1", `"app.kubernetes.io/name":"tenant-operator"`, httpProbe, "False", 4, ""),
		pod("loop-runtime-system", "api-1", `"app.kubernetes.io/name":"api"`, httpProbe, "True", 0, ""),
		pod("tenant-a", "app-1", `"app":"x"`, tcpProbe, "True", 0, ""),
		pod("tenant-a", "exec-only", `"app":"y"`, execProbe, "True", 0, ""),
		pod("tenant-a", "host", `"app":"z"`, tcpProbe, "True", 0, `"hostNetwork":true,`),
		pod("tenant-b", "no-policy", `"app":"x"`, tcpProbe, "True", 0, ""),
	}, ",") + `]}`

	got, err := ProbedPodsUnderPolicy([]byte(pods), []byte(probePolicies))

	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, p := range got {
		lines = append(lines, p.String())
	}
	want := []string{
		"loop-runtime-system/tenant-operator-1 (ready=false, restarts=4, policies tenant-operator)",
		"tenant-a/app-1 (ready=true, restarts=0, policies allow-ingress-traefik,deny-all)",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("ProbedPodsUnderPolicy =\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

func TestProbedPodsUnderPolicy_FailsOnAnAnswerThatIsNotJSON(t *testing.T) {
	if _, err := ProbedPodsUnderPolicy([]byte("No resources found"), []byte(probePolicies)); err == nil {
		t.Fatal("no error for pods that are not JSON")
	}
	if _, err := ProbedPodsUnderPolicy([]byte(`{"items":[]}`), []byte("<html>")); err == nil {
		t.Fatal("no error for policies that are not JSON")
	}
}
