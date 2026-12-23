// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"errors"
	"strings"
	"testing"
	"time"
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
		"another controller": {map[string]string{"controller": "operator"}, "the only controller"},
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
