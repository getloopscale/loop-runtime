// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"strings"
	"testing"
)

// The grafana/promtail chart runs its pod as uid 0 and gid 0 unless the values say
// otherwise, and staging ran it that way in every cluster (getloopscale/loop-runtime#531).
// On a node the kubelet writes the container logs as root:root, 0750 for /var/log/pods
// and 0640 for each file (checked on a staging kind node on 2026-12-15), so a non-root
// promtail reads them through group 0. Its positions file lives on the hostPath
// /run/promtail, which the kubelet creates owned by root: an init container hands that
// directory to promtail's uid before promtail starts.
func TestPromtailRunsAsNonRoot(t *testing.T) {
	cases := []struct {
		name, helmfile, env string
		extraEnv            []string
	}{
		{"staging core", "core.helmfile.yaml.gotmpl", "staging", stagingMonitoringOutputs()},
		{"staging build", "build.helmfile.yaml.gotmpl", "staging", stagingMonitoringOutputs()},
		{"staging cell", "cell.helmfile.yaml.gotmpl", "staging", stagingMonitoringOutputs()},
		{"dev build", "build.helmfile.yaml.gotmpl", "dev", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			values := helmfileValues(t, c.helmfile, c.env, "promtail", c.extraEnv...)

			uid := numeric(dig(values, "podSecurityContext", "runAsUser"))
			if uid == nil || *uid == 0 {
				t.Fatalf("podSecurityContext.runAsUser = %v, want a non-zero uid (the chart default is 0)", dig(values, "podSecurityContext", "runAsUser"))
			}
			if got := dig(values, "podSecurityContext", "runAsNonRoot"); got != true {
				t.Errorf("podSecurityContext.runAsNonRoot = %v, want true", got)
			}
			if gid := numeric(dig(values, "podSecurityContext", "runAsGroup")); gid == nil || *gid == 0 {
				t.Errorf("podSecurityContext.runAsGroup = %v, want a non-zero gid (the chart default is 0)", dig(values, "podSecurityContext", "runAsGroup"))
			}
			readsRootGroup := false
			groups, _ := dig(values, "podSecurityContext", "supplementalGroups").([]any)
			for _, g := range groups {
				if n := numeric(g); n != nil && *n == 0 {
					readsRootGroup = true
				}
			}
			if !readsRootGroup {
				t.Errorf("podSecurityContext.supplementalGroups = %v, want group 0, the group of the 0640 log files under /var/log/pods", groups)
			}
			if got := dig(values, "containerSecurityContext", "allowPrivilegeEscalation"); got != false {
				t.Errorf("containerSecurityContext.allowPrivilegeEscalation = %v, want false", got)
			}

			assertPositionsDirHandedTo(t, values, *uid)
		})
	}
}

// assertPositionsDirHandedTo checks that an init container mounts the positions volume
// at /run/promtail and changes its owner to uid, holding no capability but CHOWN.
func assertPositionsDirHandedTo(t *testing.T, values map[string]any, uid int) {
	t.Helper()
	inits, _ := values["initContainer"].([]any)
	for _, i := range inits {
		init, _ := i.(map[string]any)
		mounted := false
		mounts, _ := init["volumeMounts"].([]any)
		for _, m := range mounts {
			if dig(m, "name") == "run" && dig(m, "mountPath") == "/run/promtail" {
				mounted = true
			}
		}
		if !mounted {
			continue
		}
		var command []string
		for _, part := range append(asList(init["command"]), asList(init["args"])...) {
			command = append(command, fmt.Sprint(part))
		}
		script := strings.Join(command, " ")
		if !strings.Contains(script, fmt.Sprintf("chown -R %d:", uid)) || !strings.Contains(script, "/run/promtail") {
			t.Errorf("init container %v runs %q, want it to chown -R /run/promtail to uid %d", init["name"], script, uid)
		}
		added := asList(dig(init, "securityContext", "capabilities", "add"))
		if len(added) != 1 || added[0] != "CHOWN" {
			t.Errorf("init container %v adds capabilities %v, want only CHOWN", init["name"], added)
		}
		if dropped := asList(dig(init, "securityContext", "capabilities", "drop")); len(dropped) != 1 || dropped[0] != "ALL" {
			t.Errorf("init container %v drops capabilities %v, want ALL", init["name"], dropped)
		}
		if got := dig(init, "securityContext", "allowPrivilegeEscalation"); got != false {
			t.Errorf("init container %v allowPrivilegeEscalation = %v, want false", init["name"], got)
		}
		return
	}
	t.Errorf("no init container mounts the positions volume `run` at /run/promtail; initContainer = %v", inits)
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func numeric(v any) *int {
	switch n := v.(type) {
	case int:
		return &n
	case int64:
		i := int(n)
		return &i
	case float64:
		i := int(n)
		return &i
	}
	return nil
}
