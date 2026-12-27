// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/operators/internal/pausedpage"
)

// The paused responder needs none of the delivery agent's settings: it holds no credentials
// and talks to no API.
func TestLoadConfigReadsThePausedRespondersSettings(t *testing.T) {
	cfg, err := loadConfig([]string{"--controller=paused-responder"})
	if err != nil {
		t.Fatalf("loadConfig = %v", err)
	}
	if cfg.pausedAddr != ":8080" || cfg.healthProbeAddr != ":8081" {
		t.Fatalf("addresses %q and %q, want :8080 and :8081", cfg.pausedAddr, cfg.healthProbeAddr)
	}
	if _, err := loadConfig([]string{"--controller=paused-responder", "--paused-bind-address="}); !errors.Is(err, errInvalidSetting) {
		t.Fatalf("an empty --paused-bind-address was accepted: %v", err)
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// The responder answers the paused page on its port and is ready once it listens; told to
// stop, it stops being ready and returns.
func TestPausedResponderServesThePausedPageUntilStopped(t *testing.T) {
	cfg := config{controller: ControllerPausedResponder, pausedAddr: freeAddr(t), healthProbeAddr: freeAddr(t)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runPausedResponder(ctx, cfg) }()

	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := client.Get("http://" + cfg.healthProbeAddr + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the responder was not ready within 10s: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	resp, err := client.Get("http://" + cfg.pausedAddr + "/anything")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get(pausedpage.StateHeader) != "paused" {
		t.Fatalf("the responder answered %d with state %q, want 503 paused", resp.StatusCode, resp.Header.Get(pausedpage.StateHeader))
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the responder stopped with %v", err)
		}
	case <-time.After(pausedDrain + 5*time.Second):
		t.Fatal("the responder did not stop after its context ended")
	}
}
