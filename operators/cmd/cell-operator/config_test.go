// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

func TestLoadConfigReadsTheDeliveryAgentsSettings(t *testing.T) {
	cfg, err := loadConfig([]string{
		"--controller=delivery-agent", "--cell-id=cell-0", "--gateway-url=https://cells.example", "--credentials-dir=/var/run/cell",
	})
	if err != nil {
		t.Fatalf("loadConfig = %v", err)
	}
	if cfg.certFile() != "/var/run/cell/tls.crt" || cfg.keyFile() != "/var/run/cell/tls.key" || cfg.serverCAFile() != "/var/run/cell/ca.crt" {
		t.Fatalf("credential files %s %s %s", cfg.certFile(), cfg.keyFile(), cfg.serverCAFile())
	}
	if cfg.platformNamespace != "loop-runtime-system" || cfg.batch != 16 || cfg.statusInterval != 10*time.Second {
		t.Fatalf("defaults %+v", cfg)
	}
}

func TestLoadConfigRefusesWhatTheControllerCannotRunWith(t *testing.T) {
	base := map[string]string{
		"controller": "delivery-agent", "cell-id": "cell-0", "gateway-url": "https://cells.example", "credentials-dir": "/var/run/cell",
	}
	for name, tc := range map[string]struct {
		set  map[string]string
		want string
	}{
		"no controller":      {map[string]string{"controller": ""}, "--controller"},
		"another controller": {map[string]string{"controller": "operator"}, "the controllers are"},
		"no cell":            {map[string]string{"cell-id": ""}, "--cell-id is required"},
		"no gateway":         {map[string]string{"gateway-url": ""}, "--gateway-url is required"},
		"no credentials":     {map[string]string{"credentials-dir": ""}, "--credentials-dir is required"},
		"no namespace":       {map[string]string{"platform-namespace": ""}, "--platform-namespace is required"},
		"batch of zero":      {map[string]string{"batch": "0"}, "outside 1 to 1000"},
		"batch too large":    {map[string]string{"batch": "1001"}, "outside 1 to 1000"},
		"no status interval": {map[string]string{"status-interval": "0s"}, "--status-interval"},
		"no request timeout": {map[string]string{"request-timeout": "0s"}, "--request-timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			var args []string
			merged := map[string]string{}
			for k, v := range base {
				merged[k] = v
			}
			for k, v := range tc.set {
				merged[k] = v
			}
			for k, v := range merged {
				args = append(args, "--"+k+"="+v)
			}
			_, err := loadConfig(args)
			if !errors.Is(err, errInvalidSetting) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig = %v, want an invalid setting naming %q", err, tc.want)
			}
		})
	}
	stray := []string{"--controller=delivery-agent", "--cell-id=cell-0", "--gateway-url=https://cells.example", "--credentials-dir=/var/run/cell", "stray"}
	if _, err := loadConfig(stray); !errors.Is(err, errInvalidSetting) || !strings.Contains(err.Error(), "unexpected arguments") {
		t.Fatalf("loadConfig with a stray argument = %v, want it refused", err)
	}
}

// The status interval is its own: a backoff below it, valid before the reporter came, is
// still valid.
func TestLoadConfigKeepsABackoffBelowTheStatusInterval(t *testing.T) {
	args := []string{"--controller=delivery-agent", "--cell-id=cell-0", "--gateway-url=https://cells.example", "--credentials-dir=/var/run/cell", "--poll-interval=5s", "--max-backoff=5s"}
	if _, err := loadConfig(args); err != nil {
		t.Fatalf("loadConfig = %v", err)
	}
}

// Leader election is not a setting: every agent of a cell elects, so the binary has no
// way to run one outside the election.
func TestLoadConfigHasNoWayToSkipTheElection(t *testing.T) {
	args := []string{"--controller=delivery-agent", "--cell-id=cell-0", "--gateway-url=https://cells.example", "--credentials-dir=/var/run/cell", "--leader-elect=false"}
	if _, err := loadConfig(args); err == nil {
		t.Fatal("loadConfig accepted --leader-elect=false")
	}
}

func TestLoadConfigReadsTheBarrierServersSettings(t *testing.T) {
	cfg, err := loadConfig([]string{
		"--controller=barrier-server", "--operator=system:serviceaccount:loop-runtime-system:op", "--tls-dir=/var/run/tls",
		"--fenced-controllers=system:serviceaccount:cert-manager:cert-manager, system:serviceaccount:external-secrets:external-secrets",
		"--exclusion-system=system:serviceaccount:kube-system:replicaset-controller",
	})
	if err != nil {
		t.Fatalf("loadConfig = %v", err)
	}
	if cfg.tlsCertFile() != "/var/run/tls/tls.crt" || cfg.tlsKeyFile() != "/var/run/tls/tls.key" || cfg.webhookAddr != ":9443" {
		t.Fatalf("serving settings %s %s %s", cfg.tlsCertFile(), cfg.tlsKeyFile(), cfg.webhookAddr)
	}
	if len(cfg.controllers) != 2 || cfg.controllers[1] != "system:serviceaccount:external-secrets:external-secrets" {
		t.Fatalf("fenced controllers %q", cfg.controllers)
	}
	if !slices.Equal(cfg.systemCreators, barrier.SystemCreators) {
		t.Fatalf("system creators %q, want barrier.SystemCreators by default", cfg.systemCreators)
	}
}

func TestLoadConfigRefusesABarrierServerWithoutWhatItNeeds(t *testing.T) {
	base := []string{"--controller=barrier-server", "--operator=op", "--tls-dir=/var/run/tls"}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no operator":        {[]string{"--operator="}, "--operator is required"},
		"no key pair":        {[]string{"--tls-dir="}, "--tls-dir is required"},
		"no system creators": {[]string{"--system-creators="}, "--system-creators is required"},
		"no namespace":       {[]string{"--platform-namespace="}, "--platform-namespace is required"},
		"no webhook address": {[]string{"--webhook-bind-address="}, "--webhook-bind-address is required"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadConfig(append(slices.Clone(base), tc.args...))
			if !errors.Is(err, errInvalidSetting) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig = %v, want an invalid setting naming %q", err, tc.want)
			}
		})
	}
}

// The manager elects on one lease per cell, in the platform namespace, and gives the lease
// up when it stops, so the next agent need not wait it out.
func TestManagerElectsOnTheCellsLease(t *testing.T) {
	cfg, err := loadConfig([]string{"--controller=delivery-agent", "--cell-id=cell-0", "--gateway-url=https://cells.example", "--credentials-dir=/var/run/cell"})
	if err != nil {
		t.Fatal(err)
	}
	opts := managerOptions(cfg, nil)
	if !opts.LeaderElection || opts.LeaderElectionID != LeaseName || opts.LeaderElectionNamespace != cfg.platformNamespace || !opts.LeaderElectionReleaseOnCancel {
		t.Fatalf("election %v on %s/%s, release on cancel %v; want an election on %s/%s that releases the lease",
			opts.LeaderElection, opts.LeaderElectionNamespace, opts.LeaderElectionID, opts.LeaderElectionReleaseOnCancel, cfg.platformNamespace, LeaseName)
	}
}

// The agent's claims name gzip, so the gateway sends it snapshots whose canonical bytes are
// past what travels; a client without it would be sent the identity only.
func TestTheAgentsClaimsNameGzip(t *testing.T) {
	got := gatewayClientConfig(config{gatewayURL: "https://gateway.test"}, nil)
	if !slices.Equal(got.SnapshotEncodings, []string{cellapi.SnapshotEncodingGzip}) {
		t.Fatalf("the agent's client names encodings %v, want gzip", got.SnapshotEncodings)
	}
}

// The release operator derives no preview twin unless --router-preview-port names the routers'
// preview entry point, so routers without one are never sent a twin they would disable, and a
// port without the TLSOption the twins name is refused at the start instead of stalling every
// candidate on an invalid snapshot.
func TestLoadConfigReadsTheReleaseOperatorsPreviewSettings(t *testing.T) {
	base := []string{"--controller=" + ControllerReleaseOperator, "--operator=system:serviceaccount:loop-runtime-system:cell-operator"}
	cfg, err := loadConfig(base)
	if err != nil {
		t.Fatalf("loadConfig = %v", err)
	}
	if cfg.routerPreviewPort != "" || cfg.routerPreviewTLSOption != "preview" {
		t.Fatalf("preview defaults: port %q, TLSOption %q; want no port and the preview TLSOption", cfg.routerPreviewPort, cfg.routerPreviewTLSOption)
	}
	cfg, err = loadConfig(append(base, "--router-preview-port=9002", "--router-preview-tls-option=plain"))
	if err != nil {
		t.Fatalf("loadConfig with the preview settings = %v", err)
	}
	if cfg.routerPreviewPort != "9002" || cfg.routerPreviewTLSOption != "plain" {
		t.Fatalf("preview settings: port %q, TLSOption %q; want 9002 and plain", cfg.routerPreviewPort, cfg.routerPreviewTLSOption)
	}
	if _, err := loadConfig(append(base, "--router-preview-port=9002", "--router-preview-tls-option=")); !errors.Is(err, errInvalidSetting) || !strings.Contains(err.Error(), "--router-preview-tls-option") {
		t.Fatalf("loadConfig with a preview port and no TLSOption = %v, want an invalid setting naming --router-preview-tls-option", err)
	}
	if _, err := loadConfig(append(base, "--router-preview-tls-option=")); err != nil {
		t.Fatalf("loadConfig with no preview port and no TLSOption = %v, want it accepted: no twin names one", err)
	}
}
