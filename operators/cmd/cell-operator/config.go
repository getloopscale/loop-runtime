// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"time"
)

// ControllerDeliveryAgent is the cell's delivery agent. The cell operator that applies
// the releases runs from the same binary under another ServiceAccount; until it exists
// this is the only controller.
const ControllerDeliveryAgent = "delivery-agent"

// The files of the cell's credentials directory: the cell's key pair, as a
// kubernetes.io/tls Secret holds it, and the bundle of the CA that issues the gateway's
// certificate.
const (
	certFileName     = "tls.crt"
	keyFileName      = "tls.key"
	serverCAFileName = "ca.crt"
)

var errInvalidSetting = errors.New("invalid setting")

type config struct {
	controller        string
	cellID            string
	gatewayURL        string
	credentialsDir    string
	platformNamespace string
	batch             int
	pollInterval      time.Duration
	maxBackoff        time.Duration
	replyAttempts     int
	statusInterval    time.Duration
	requestTimeout    time.Duration
	maxClaimBytes     int64
	healthProbeAddr   string
	metricsAddr       string
}

func (c config) certFile() string     { return filepath.Join(c.credentialsDir, certFileName) }
func (c config) keyFile() string      { return filepath.Join(c.credentialsDir, keyFileName) }
func (c config) serverCAFile() string { return filepath.Join(c.credentialsDir, serverCAFileName) }

// loadConfig reads the flags and refuses to start without what the controller needs.
func loadConfig(args []string) (config, error) {
	var cfg config
	fs := flag.NewFlagSet("cell-operator", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&cfg.controller, "controller", "", "The controller this process runs: "+ControllerDeliveryAgent+".")
	fs.StringVar(&cfg.cellID, "cell-id", "", "The cell this process runs in, as its certificate names it.")
	fs.StringVar(&cfg.gatewayURL, "gateway-url", "", "The https URL of the API's cell gateway, without a path.")
	fs.StringVar(&cfg.credentialsDir, "credentials-dir", "", "Directory holding the cell's "+certFileName+" and "+keyFileName+" and the gateway CA bundle "+serverCAFileName+".")
	fs.StringVar(&cfg.platformNamespace, "platform-namespace", "loop-runtime-system", "Namespace of the cell's EnvironmentRegistrations and of the leader election lease.")
	fs.IntVar(&cfg.batch, "batch", 16, "How many commands one claim asks for.")
	fs.DurationVar(&cfg.pollInterval, "poll-interval", 5*time.Second, "Pause after a claim that brought fewer commands than the batch.")
	fs.DurationVar(&cfg.maxBackoff, "max-backoff", time.Minute, "Longest pause after failed claims.")
	fs.IntVar(&cfg.replyAttempts, "reply-attempts", 3, "How many times one reply is sent while its outcome is unknown.")
	// Unset, it is the poll interval: a refused status is accepted only after an
	// acknowledgement or a rebind the agent handles in a claim round, so the agent reports
	// once per round, and reporting faster than it claims gets nothing accepted sooner
	// (formal/delivery/StatusBinding.tla, H3).
	fs.DurationVar(&cfg.statusInterval, "status-interval", 0, "How often the status of every environment is reported, changed or not; at least --poll-interval, which it is when unset.")
	fs.DurationVar(&cfg.requestTimeout, "request-timeout", 30*time.Second, "Bound of one request to the gateway, its answer included.")
	fs.Int64Var(&cfg.maxClaimBytes, "max-claim-bytes", 32<<20, "Largest answer to a claim the agent reads.")
	fs.StringVar(&cfg.healthProbeAddr, "health-probe-bind-address", ":8081", "The address the health probe endpoint binds to.")
	fs.StringVar(&cfg.metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to; 0 disables it.")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	if fs.NArg() > 0 {
		return config{}, fmt.Errorf("%w: unexpected arguments %q", errInvalidSetting, fs.Args())
	}
	if cfg.controller != ControllerDeliveryAgent {
		return config{}, fmt.Errorf("%w: --controller %q: the only controller is %q", errInvalidSetting, cfg.controller, ControllerDeliveryAgent)
	}
	for name, value := range map[string]string{
		"--cell-id": cfg.cellID, "--gateway-url": cfg.gatewayURL, "--credentials-dir": cfg.credentialsDir, "--platform-namespace": cfg.platformNamespace,
	} {
		if value == "" {
			return config{}, fmt.Errorf("%w: %s is required", errInvalidSetting, name)
		}
	}
	if cfg.statusInterval == 0 {
		cfg.statusInterval = cfg.pollInterval
	}
	if cfg.statusInterval < cfg.pollInterval {
		return config{}, fmt.Errorf("%w: --status-interval %s is below --poll-interval %s", errInvalidSetting, cfg.statusInterval, cfg.pollInterval)
	}
	// The gateway refuses a claim above its max batch, which is at most 1000.
	if cfg.batch < 1 || cfg.batch > 1000 {
		return config{}, fmt.Errorf("%w: --batch %d is outside 1 to 1000", errInvalidSetting, cfg.batch)
	}
	return cfg, nil
}
