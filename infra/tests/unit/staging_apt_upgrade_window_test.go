// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Ubuntu's apt-daily-upgrade.timer fires at 06:00 with up to 60 minutes of random delay, the
// window of the nightly rebuild. On 2026-12-03 unattended-upgrades restarted services in the
// middle of the rebuild and it failed (getloopscale/loop-runtime#322). The nightly task installs
// a drop-in that moves the upgrade to a fixed hour well before the rebuild.
func TestTheHostUpgradesPackagesOutsideTheRebuildWindow(t *testing.T) {
	root := repoRoot()
	dropIn := filepath.Join("infra", "staging", "systemd", "apt-daily-upgrade.timer.d", "rebuild-window.conf")
	body, err := os.ReadFile(filepath.Join(root, dropIn))
	if err != nil {
		t.Fatalf("no drop-in for apt-daily-upgrade.timer: %v", err)
	}
	lines := strings.Split(string(body), "\n")
	if !contains(lines, "OnCalendar=") {
		t.Error("the drop-in does not clear Ubuntu's OnCalendar first, so the 06:00 schedule stays")
	}
	if !contains(lines, "RandomizedDelaySec=0") {
		t.Error("the drop-in keeps a random delay, which can push the upgrade into the rebuild window")
	}
	at := regexp.MustCompile(`(?m)^OnCalendar=\*-\*-\* (\d{2}):(\d{2})`).FindStringSubmatch(string(body))
	if at == nil {
		t.Fatal("the drop-in sets no daily OnCalendar")
	}
	hour, _ := strconv.Atoi(at[1])
	if hour >= 5 && hour <= 7 {
		t.Errorf("apt-daily-upgrade runs at %s:%s, inside the 05:00 to 07:59 window of the 06:00 rebuild", at[1], at[2])
	}

	task, err := os.ReadFile(filepath.Join(root, "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(task), dropIn) {
		t.Errorf("taskfiles/staging.yml does not install %s", dropIn)
	}
}

// On 2026-12-10 the 03:00 upgrade replaced glibc, and needrestart restarted containerd and the
// emulator services. Every container of the emulated clusters died, and staging stayed down
// until the next rebuild (getloopscale/loop-runtime#409). The nightly task installs a
// needrestart drop-in that leaves the services staging runs on alone.
func TestTheHostUpgradeNeverRestartsTheServicesStagingRunsOn(t *testing.T) {
	root := repoRoot()
	dropIn := filepath.Join("infra", "staging", "needrestart", "keep-staging-running.conf")
	body, err := os.ReadFile(filepath.Join(root, dropIn))
	if err != nil {
		t.Fatalf("no needrestart drop-in: %v", err)
	}
	var excluded []*regexp.Regexp
	for _, m := range regexp.MustCompile(`\$nrconf\{override_rc\}\{qr\((.+?)\)\}\s*=\s*0;`).FindAllStringSubmatch(string(body), -1) {
		excluded = append(excluded, regexp.MustCompile(m[1]))
	}
	for _, unit := range []string{"containerd.service", "docker.service", "aws-emulator.service", "aws-emulator-eks.service",
		"aws-emulator-localhost.service", "loop-runtime-edge.service", "loop-runtime-db-entry.service"} {
		kept := false
		for _, re := range excluded {
			kept = kept || re.MatchString(unit)
		}
		if !kept {
			t.Errorf("needrestart may restart %s", unit)
		}
	}
	for _, re := range excluded {
		if re.MatchString("ssh.service") {
			t.Errorf("the pattern %s also keeps unrelated services from restarting", re)
		}
	}

	task, err := os.ReadFile(filepath.Join(root, "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(task), dropIn) {
		t.Errorf("taskfiles/staging.yml does not install %s", dropIn)
	}
}
