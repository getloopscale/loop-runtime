// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// The staging end of the tunnel to the metrics store (infra/staging/metrics-store/wireguard.sh
// peer): which local packets it keeps out of the tunnel, and how it replaces a configuration
// that changed.

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	metricsStoreKey     = "xTIBA5rboUvnH4htodjb6e697QjLERt1NAB4mZqp8Dg="
	metricsStoreAddress = "189.24.5.18"
	metricsTunnelConf   = "etc/wireguard/wg-metrics.conf"
)

// metricsTunnelCommands: the host's tools, recorded in $STUB/calls. The interface is up
// while $STUB/active exists; stopping it copies the configuration wg-quick down reads to
// $STUB/conf-at-stop, and starting it copies the one wg-quick up reads to $STUB/conf-at-start.
var metricsTunnelCommands = map[string]string{
	"systemctl": `echo "systemctl $*" >>"$STUB/calls"
conf="$HOST_ROOT/` + metricsTunnelConf + `"
case "$1" in
  is-active) [[ -f $STUB/active ]] ;;
  stop) cp "$conf" "$STUB/conf-at-stop"; rm -f "$STUB/active" ;;
  start|restart) cp "$conf" "$STUB/conf-at-start"; touch "$STUB/active" ;;
  enable) ;;
  *) echo "unexpected systemctl $*" >&2; exit 99 ;;
esac`,
	"wg": `case "$1" in genkey) echo PRIVATE-KEY-OF-THE-TEST ;; pubkey) echo xTIBA5rboUvnH4htodjb6e697QjLERt1NAB4mZqp8Dg= ;; *) exit 2 ;; esac`,
	"iptables": `echo "unexpected iptables $*" >&2; exit 99`,
	"ufw":      `echo "unexpected ufw $*" >&2; exit 99`,
}

type metricsTunnel struct {
	stub clusterStub
	root string
}

func newMetricsTunnel(t *testing.T) metricsTunnel {
	t.Helper()
	return metricsTunnel{stub: newClusterStub(t, metricsTunnelCommands, map[string]string{}), root: t.TempDir()}
}

func (m metricsTunnel) peer() (string, error) {
	m.stub.t.Helper()
	cmd := exec.Command("bash", filepath.Join("infra", "staging", "metrics-store", "wireguard.sh"), "peer", metricsStoreKey, metricsStoreAddress)
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(m.stub.dir, "bin")+":"+os.Getenv("PATH"),
		"STUB="+m.stub.dir, "HOST_ROOT="+m.root)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (m metricsTunnel) conf() string {
	m.stub.t.Helper()
	return readFile(m.stub.t, filepath.Join(m.root, metricsTunnelConf))
}

// ownerRule is an iptables rule of the OUTPUT chain on the tunnel that matches on the owner
// of the packet's socket.
type ownerRule struct {
	inverted bool
	from, to uint64
	target   string
}

// matches says whether the rule matches a packet whose socket belongs to uid, or a packet
// with no owner (owned false), as the kernel's xt_owner decides: a packet with no socket
// behind it, or one whose socket has no file (the kernel's own control sockets, a socket
// its process already closed), fails the uid test, so it matches only an inverted rule.
func (r ownerRule) matches(owned bool, uid uint64) bool {
	if !owned {
		return r.inverted
	}
	return (uid >= r.from && uid <= r.to) != r.inverted
}

// ownerRules reads the rules a configuration line of the given key ("PostUp" or "PostDown")
// installs with the owner match on the tunnel's OUTPUT, failing on one it cannot read.
func ownerRules(t *testing.T, conf, key, action string) []ownerRule {
	t.Helper()
	var rules []ownerRule
	for _, line := range strings.Split(conf, "\n") {
		value, ok := strings.CutPrefix(line, key+" = ")
		if !ok || !strings.Contains(value, "-m owner") {
			continue
		}
		args := strings.Fields(value)
		if len(args) < 4 || args[0] != "iptables" || args[1] != action || args[2] != "OUTPUT" {
			t.Fatalf("%s line is not an iptables %s on OUTPUT: %q", key, action, line)
		}
		r := ownerRule{}
		spec := ""
		for i := 3; i < len(args); i++ {
			switch args[i] {
			case "!":
				if i+1 < len(args) && args[i+1] == "--uid-owner" {
					r.inverted = true
				}
			case "--uid-owner":
				if i+1 < len(args) {
					spec = args[i+1]
				}
			case "-j":
				if i+1 < len(args) {
					r.target = args[i+1]
				}
			}
		}
		from, to, isRange := strings.Cut(spec, "-")
		if !isRange {
			to = from
		}
		var err error
		if r.from, err = strconv.ParseUint(from, 10, 32); err != nil {
			t.Fatalf("%s line has no uid to match: %q", key, line)
		}
		if r.to, err = strconv.ParseUint(to, 10, 32); err != nil {
			t.Fatalf("%s line has no uid to match: %q", key, line)
		}
		rules = append(rules, r)
	}
	return rules
}

func rejected(rules []ownerRule, owned bool, uid uint64) bool {
	for _, r := range rules {
		if r.target == "REJECT" && r.matches(owned, uid) {
			return true
		}
	}
	return false
}

func TestTheMetricsTunnelRejectsOnlyPacketsOfLocalUsersOtherThanRoot(t *testing.T) {
	m := newMetricsTunnel(t)
	if out, err := m.peer(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	conf := m.conf()
	rules := ownerRules(t, conf, "PostUp", "-I")
	if len(rules) == 0 {
		t.Fatalf("the configuration installs no owner rule on the tunnel's OUTPUT:\n%s", conf)
	}
	// Packets with no owner: an echo reply, an ACK or RST of a socket in TIME_WAIT or already
	// closed. The store's ping and the end of every connection the staging host closes first.
	if rejected(rules, false, 0) {
		t.Errorf("the kernel's own packets, which have no owner, are rejected:\n%s", conf)
	}
	if rejected(rules, true, 0) {
		t.Errorf("root's packets are rejected:\n%s", conf)
	}
	// The sandboxes' rootless Docker runs as such a user.
	for _, uid := range []uint64{1, 1000, 65534, 4294967294} {
		if !rejected(rules, true, uid) {
			t.Errorf("a packet of uid %d is not rejected:\n%s", uid, conf)
		}
	}
	// What PostUp inserts PostDown deletes, rule for rule, or a restart stacks them.
	removed := ownerRules(t, conf, "PostDown", "-D")
	if len(removed) != len(rules) {
		t.Fatalf("PostUp installs %d owner rules and PostDown removes %d:\n%s", len(rules), len(removed), conf)
	}
	for i := range rules {
		if rules[i] != removed[i] {
			t.Errorf("PostDown removes %+v, PostUp installed %+v", removed[i], rules[i])
		}
	}
	if strings.Contains(conf, "PRIVATE-KEY-OF-THE-TEST") {
		t.Errorf("the private key is in the configuration:\n%s", conf)
	}
	if !strings.Contains(conf, "PostUp = wg set %i private-key /etc/wireguard/wg-metrics.key\n") {
		t.Errorf("the configuration does not read the host's key file:\n%s", conf)
	}
}

// wg-quick down runs the PostDown lines of the file on disk. Written first, the new file
// would leave the old rule in place and delete one that was never added.
func TestTheMetricsTunnelStopsWithItsOldConfigurationBeforeWritingTheNewOne(t *testing.T) {
	m := newMetricsTunnel(t)
	old := "[Interface]\nPostDown = iptables -D OUTPUT -o %i -m owner ! --uid-owner 0 -j REJECT\n"
	if err := os.MkdirAll(filepath.Join(m.root, "etc/wireguard"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.root, metricsTunnelConf), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.stub.dir, "active"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := m.peer(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	stopped, err := os.ReadFile(filepath.Join(m.stub.dir, "conf-at-stop"))
	if err != nil {
		t.Fatalf("the running interface was not stopped before its configuration changed:\n%s", m.stub.calls())
	}
	if string(stopped) != old {
		t.Errorf("the interface stopped with a configuration other than the one it ran:\n%s", stopped)
	}
	started := readFile(t, filepath.Join(m.stub.dir, "conf-at-start"))
	if started != m.conf() {
		t.Errorf("the interface started with a configuration other than the one written:\n%s", started)
	}
	if strings.Contains(m.stub.calls(), "systemctl restart") {
		t.Errorf("the interface was restarted, so wg-quick down read the new file:\n%s", m.stub.calls())
	}
}

func TestTheMetricsTunnelIsLeftRunningWhenItsConfigurationIsTheSame(t *testing.T) {
	m := newMetricsTunnel(t)
	if out, err := m.peer(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	first := m.stub.calls()
	if out, err := m.peer(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	again := strings.TrimPrefix(m.stub.calls(), first)
	if strings.Contains(again, "stop") || strings.Contains(again, "start") {
		t.Errorf("a second run with the same configuration touched the interface:\n%s", again)
	}
}
