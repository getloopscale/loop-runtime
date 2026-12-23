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
	if cfg.platformNamespace != "loop-runtime-system" || cfg.batch != 16 {
		t.Fatalf("defaults %+v", cfg)
	}
}

// Unset, the status interval is the poll interval, whatever that is set to.
func TestLoadConfigReportsOncePerPollIntervalByDefault(t *testing.T) {
	base := []string{"--controller=delivery-agent", "--cell-id=cell-0", "--gateway-url=https://cells.example", "--credentials-dir=/var/run/cell"}
	for _, tc := range []struct {
		args []string
		want time.Duration
	}{
		{nil, 5 * time.Second},
		{[]string{"--poll-interval=12s"}, 12 * time.Second},
		{[]string{"--poll-interval=2s", "--status-interval=30s"}, 30 * time.Second},
		{[]string{"--poll-interval=5s", "--status-interval=1s"}, time.Second},
	} {
		cfg, err := loadConfig(append(append([]string(nil), base...), tc.args...))
		if err != nil || cfg.statusInterval != tc.want {
			t.Fatalf("loadConfig(%q) = status interval %s, %v; want %s", tc.args, cfg.statusInterval, err, tc.want)
		}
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
		"zero status":        {map[string]string{"status-interval": "0s"}, "--status-interval 0s is not positive"},
		"negative status":    {map[string]string{"status-interval": "-5s"}, "is not positive"},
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

// Leader election is not a setting: every agent of a cell elects, so the binary has no
// way to run one outside the election.
func TestLoadConfigHasNoWayToSkipTheElection(t *testing.T) {
	args := []string{"--controller=delivery-agent", "--cell-id=cell-0", "--gateway-url=https://cells.example", "--credentials-dir=/var/run/cell", "--leader-elect=false"}
	if _, err := loadConfig(args); err == nil {
		t.Fatal("loadConfig accepted --leader-elect=false")
	}
}
