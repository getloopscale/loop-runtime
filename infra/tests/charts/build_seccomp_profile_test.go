// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

// The image step's seccomp profile (#1376) is moby's default profile, resolved for an amd64
// container that holds no capability, plus what rootless BuildKit needs from the user namespace it
// creates. infra/helm/build-node-profiles/seccomp/METADATA says so; this derives the profile again
// from the copied default.json, so a rule added by hand, or a copy that drifted, fails here.

type seccompArg struct {
	Index    uint   `json:"index"`
	Value    uint64 `json:"value"`
	ValueTwo uint64 `json:"valueTwo,omitempty"`
	Op       string `json:"op"`
}

type seccompRule struct {
	Names    []string     `json:"names"`
	Action   string       `json:"action"`
	Args     []seccompArg `json:"args,omitempty"`
	ErrnoRet *uint        `json:"errnoRet,omitempty"`
	Includes struct {
		Caps   []string `json:"caps,omitempty"`
		Arches []string `json:"arches,omitempty"`
	} `json:"includes,omitzero"`
	Excludes struct {
		Caps   []string `json:"caps,omitempty"`
		Arches []string `json:"arches,omitempty"`
	} `json:"excludes,omitzero"`
}

type mobyProfile struct {
	DefaultAction   string `json:"defaultAction"`
	DefaultErrnoRet uint   `json:"defaultErrnoRet"`
	ArchMap         []struct {
		Architecture     string   `json:"architecture"`
		SubArchitectures []string `json:"subArchitectures"`
	} `json:"archMap"`
	Syscalls []seccompRule `json:"syscalls"`
}

type ociRule struct {
	Names    []string     `json:"names"`
	Action   string       `json:"action"`
	Args     []seccompArg `json:"args,omitempty"`
	ErrnoRet *uint        `json:"errnoRet,omitempty"`
}

type ociProfile struct {
	DefaultAction   string    `json:"defaultAction"`
	DefaultErrnoRet uint      `json:"defaultErrnoRet"`
	Architectures   []string  `json:"architectures"`
	Syscalls        []ociRule `json:"syscalls"`
}

// The calls rootless BuildKit makes in the user namespace it creates, which moby's default
// allows only with CAP_SYS_ADMIN.
var buildKitUserNamespaceCalls = []string{"clone", "fsconfig", "fsmount", "fsopen", "fspick", "mount", "mount_setattr",
	"move_mount", "open_tree", "pivot_root", "sethostname", "setns", "umount", "umount2", "unshare"}

// runc joins a session keyring for each container it starts: KEYCTL_JOIN_SESSION_KEYRING (1),
// then KEYCTL_SETPERM (5) and KEYCTL_DESCRIBE (6). Every other keyctl operation stays refused.
var buildKitKeyctlOperations = []uint64{1, 5, 6}

func deriveBuildKitProfile(src mobyProfile) ociProfile {
	out := ociProfile{DefaultAction: src.DefaultAction, DefaultErrnoRet: src.DefaultErrnoRet}
	for _, a := range src.ArchMap {
		if a.Architecture == "SCMP_ARCH_X86_64" {
			out.Architectures = append([]string{a.Architecture}, a.SubArchitectures...)
		}
	}
	for _, r := range src.Syscalls {
		if len(r.Includes.Caps) > 0 {
			continue // the container holds no capability
		}
		if len(r.Includes.Arches) > 0 && !slices.Contains(r.Includes.Arches, "amd64") {
			continue
		}
		if slices.Contains(r.Excludes.Arches, "amd64") {
			continue
		}
		names := slices.Clone(r.Names)
		slices.Sort(names)
		out.Syscalls = append(out.Syscalls, ociRule{Names: names, Action: r.Action, Args: r.Args, ErrnoRet: r.ErrnoRet})
	}
	out.Syscalls = append(out.Syscalls, ociRule{Names: buildKitUserNamespaceCalls, Action: "SCMP_ACT_ALLOW"})
	for _, op := range buildKitKeyctlOperations {
		out.Syscalls = append(out.Syscalls, ociRule{Names: []string{"keyctl"}, Action: "SCMP_ACT_ALLOW",
			Args: []seccompArg{{Index: 0, Value: op, Op: "SCMP_CMP_EQ"}}})
	}
	return out
}

func readJSON(t *testing.T, path string, into any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, into); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}

func TestTheImageStepProfileIsMobysDefaultPlusTheUserNamespace(t *testing.T) {
	dir := filepath.Join(repoRoot(t), "infra/helm/build-node-profiles/seccomp")
	var src mobyProfile
	readJSON(t, filepath.Join(dir, "default.json"), &src)
	var got ociProfile
	readJSON(t, filepath.Join(dir, "buildkit-rootless.json"), &got)

	if want := deriveBuildKitProfile(src); !reflect.DeepEqual(got, want) {
		gb, _ := json.MarshalIndent(got, "", " ")
		wb, _ := json.MarshalIndent(want, "", " ")
		t.Fatalf("buildkit-rootless.json is not moby's default.json resolved for amd64 without capabilities plus the user namespace calls.\ngot:\n%.3000s\nwant:\n%.3000s", gb, wb)
	}
}

// What the profile must keep refusing whatever else changes: the calls a process escaping
// BuildKit's own sandbox would use against the node's kernel.
func TestTheImageStepProfileRefusesKernelAttackSurface(t *testing.T) {
	var p ociProfile
	readJSON(t, filepath.Join(repoRoot(t), "infra/helm/build-node-profiles/seccomp/buildkit-rootless.json"), &p)
	if p.DefaultAction != "SCMP_ACT_ERRNO" {
		t.Fatalf("defaultAction = %s, want SCMP_ACT_ERRNO: a call the profile does not name must be refused", p.DefaultAction)
	}
	refused := []string{"bpf", "perf_event_open", "add_key", "request_key", "init_module", "finit_module",
		"delete_module", "kexec_load", "kexec_file_load", "open_by_handle_at", "fanotify_init",
		"quotactl", "syslog", "swapon", "reboot", "settimeofday", "iopl", "ioperm", "userfaultfd", "keyctl"}
	for _, r := range p.Syscalls {
		if r.Action != "SCMP_ACT_ALLOW" {
			continue
		}
		for _, name := range r.Names {
			if !slices.Contains(refused, name) {
				continue
			}
			if name == "keyctl" && len(r.Args) == 1 && r.Args[0].Index == 0 && r.Args[0].Op == "SCMP_CMP_EQ" &&
				slices.Contains(buildKitKeyctlOperations, r.Args[0].Value) {
				continue
			}
			t.Errorf("the profile allows %s %v", name, r.Args)
		}
	}
}
