// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/validation"
)

// helm template renders a port name the API server refuses without a word: the name is
// only checked when the object is applied. A container port named resolver-metrics, one
// character over the IANA_SVC_NAME limit of 15, passed every chart test and stopped the
// staging deploy of loop-edge (#1787). These checks apply the API server's own rules to
// every rendered manifest.

// invalidPortNames walks a decoded manifest and reports every port name the API server
// would refuse: a container port's name and a port a probe, lifecycle hook or Service
// targets by name must be an IANA_SVC_NAME, and a Service port's name a DNS-1123 label. It
// also counts the names it checked.
func invalidPortNames(node any, path string, inService bool) (invalid []string, checked int) {
	report := func(field, name string, errs []string) {
		checked++
		if len(errs) > 0 {
			invalid = append(invalid, fmt.Sprintf("%s.%s %q: %s", path, field, name, strings.Join(errs, "; ")))
		}
	}
	switch v := node.(type) {
	case map[string]any:
		if _, ok := v["containerPort"]; ok {
			if name, ok := v["name"].(string); ok {
				report("name", name, validation.IsValidPortName(name))
			}
		}
		if target, ok := v["targetPort"].(string); ok {
			report("targetPort", target, validation.IsValidPortName(target))
		}
		for _, handler := range []string{"httpGet", "tcpSocket"} {
			if action, ok := v[handler].(map[string]any); ok {
				if port, ok := action["port"].(string); ok {
					report(handler+".port", port, validation.IsValidPortName(port))
				}
			}
		}
		for key, child := range v {
			if key == "ports" && inService {
				if ports, ok := child.([]any); ok {
					for i, item := range ports {
						if port, ok := item.(map[string]any); ok {
							if name, ok := port["name"].(string); ok {
								checked++
								if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
									invalid = append(invalid, fmt.Sprintf("%s.ports[%d].name %q: %s", path, i, name, strings.Join(errs, "; ")))
								}
							}
						}
					}
				}
			}
			found, n := invalidPortNames(child, path+"."+key, inService && key == "spec")
			invalid, checked = append(invalid, found...), checked+n
		}
	case []any:
		for i, child := range v {
			found, n := invalidPortNames(child, fmt.Sprintf("%s[%d]", path, i), false)
			invalid, checked = append(invalid, found...), checked+n
		}
	}
	return invalid, checked
}

func invalidPortNamesInRender(t *testing.T, rendered string) (invalid []string, checked int) {
	t.Helper()
	decoder := yaml.NewDecoder(strings.NewReader(rendered))
	for {
		var manifest map[string]any
		err := decoder.Decode(&manifest)
		if errors.Is(err, io.EOF) {
			return invalid, checked
		}
		if err != nil {
			t.Fatalf("decode the render: %v", err)
		}
		name := ""
		if metadata, ok := manifest["metadata"].(map[string]any); ok {
			name = fmt.Sprint(metadata["name"])
		}
		// Only a Service's spec.ports are Service ports; the walk drops the mark below spec.
		found, n := invalidPortNames(manifest, fmt.Sprintf("%v/%s", manifest["kind"], name), manifest["kind"] == "Service")
		invalid, checked = append(invalid, found...), checked+n
	}
}

func TestEveryRenderedPortNameIsOneTheAPIServerAccepts(t *testing.T) {
	// Some helmfiles install no workload with a named port (secrets, build), so the floor is
	// on the whole run, not on each render.
	total := 0
	forEachLocalReleaseRender(t, func(t *testing.T, names []string, rendered string) {
		invalid, checked := invalidPortNamesInRender(t, rendered)
		for _, violation := range invalid {
			t.Error(violation)
		}
		total += checked
		t.Logf("%d releases, %d port names: %s", len(names), checked, strings.Join(names, " "))
	})
	if total == 0 {
		t.Fatal("no render names a port: this test checked nothing")
	}
}

func TestInvalidPortNamesAreFoundWhereTheAPIServerChecksThem(t *testing.T) {
	invalid, checked := invalidPortNamesInRender(t, `
kind: Deployment
metadata: {name: edge}
spec:
  template:
    spec:
      initContainers:
        - name: setup
          ports: [{name: init-port-too-long, containerPort: 1}]
      containers:
        - name: resolver
          ports:
            - {name: resolver-metric, containerPort: 9182}
            - {name: resolver-metrics, containerPort: 9183}
            - {name: Upper, containerPort: 9184}
            - {containerPort: 9185}
          readinessProbe: {httpGet: {path: /healthz, port: probe-port-too-long}}
          livenessProbe: {tcpSocket: {port: 9182}}
          startupProbe: {tcpSocket: {port: socket-port-too-long}}
          lifecycle: {preStop: {httpGet: {path: /stop, port: "--"}}}
---
kind: Service
metadata: {name: edge}
spec:
  ports:
    - {name: a-service-port-name-longer-than-fifteen, port: 80, targetPort: target-port-too-long}
    - {name: Not_A_Label, port: 81, targetPort: 9182}
---
kind: ConfigMap
metadata: {name: not-a-service}
data: {}
spec:
  ports: [{name: Not_A_Service_Port}]
`)
	want := []string{
		`initContainers[0].ports[0].name "init-port-too-long"`,
		`containers[0].ports[1].name "resolver-metrics"`,
		`containers[0].ports[2].name "Upper"`,
		`readinessProbe.httpGet.port "probe-port-too-long"`,
		`startupProbe.tcpSocket.port "socket-port-too-long"`,
		`preStop.httpGet.port "--"`,
		`Service/edge.spec.ports[0].targetPort "target-port-too-long"`,
		`Service/edge.spec.ports[1].name "Not_A_Label"`,
	}
	if checked != 10 || len(invalid) != len(want) {
		t.Fatalf("checked %d names and found %d invalid, want 10 and %d:\n%s", checked, len(invalid), len(want), strings.Join(invalid, "\n"))
	}
	for _, fragment := range want {
		found := false
		for _, violation := range invalid {
			found = found || strings.Contains(violation, fragment)
		}
		if !found {
			t.Errorf("no violation names %s:\n%s", fragment, strings.Join(invalid, "\n"))
		}
	}
	for _, violation := range invalid {
		if strings.Contains(violation, "a-service-port-name-longer-than-fifteen") || strings.Contains(violation, "Not_A_Service_Port") {
			t.Errorf("a Service port name is a DNS label and a ConfigMap has no ports: %s", violation)
		}
	}
}
