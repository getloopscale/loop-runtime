// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/getloopscale/loop-runtime/operators/internal/registrytoken"
)

// errMissingSetting is returned when IRSA did not inject what the minter runs on.
var errMissingSetting = errors.New("required setting is missing")

type config struct {
	scope           registrytoken.Scope
	roleARN         string
	tokenFile       string
	secretName      string
	registryHost    string
	leaderElect     bool
	healthProbeAddr string
	metricsAddr     string
}

// loadConfig reads the flags and the environment IRSA injects (AWS_ROLE_ARN,
// AWS_WEB_IDENTITY_TOKEN_FILE, AWS_REGION) and refuses to start without them.
func loadConfig(args []string, getenv func(string) string) (config, error) {
	var cfg config
	var repositoryPrefix string
	fs := flag.NewFlagSet("registry-token-minter", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&repositoryPrefix, "repository-prefix", "", "Top-level ECR repository prefix of the tenant images (<prefix>/<tenant>/<app>).")
	fs.StringVar(&cfg.registryHost, "registry-host", "", "Host the tenant images are referenced by, when it is not the ECR proxy endpoint's.")
	fs.StringVar(&cfg.secretName, "secret-name", "tenant-registry-token", "Name of the docker config Secret written into each tenant namespace.")
	fs.BoolVar(&cfg.leaderElect, "leader-elect", true, "Enable leader election.")
	fs.StringVar(&cfg.healthProbeAddr, "health-probe-bind-address", ":8081", "The address the health probe endpoint binds to.")
	fs.StringVar(&cfg.metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to; 0 disables it.")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}

	cfg.roleARN = getenv("AWS_ROLE_ARN")
	cfg.tokenFile = getenv("AWS_WEB_IDENTITY_TOKEN_FILE")
	region := getenv("AWS_REGION")
	for name, value := range map[string]string{
		"AWS_ROLE_ARN":                cfg.roleARN,
		"AWS_WEB_IDENTITY_TOKEN_FILE": cfg.tokenFile,
		"AWS_REGION":                  region,
	} {
		if value == "" {
			return config{}, fmt.Errorf("%w: %s (the service account needs its eks.amazonaws.com/role-arn annotation)", errMissingSetting, name)
		}
	}
	scope, err := registrytoken.ScopeFromRoleARN(cfg.roleARN, region, repositoryPrefix)
	if err != nil {
		return config{}, fmt.Errorf("--repository-prefix, AWS_ROLE_ARN or AWS_REGION: %w", err)
	}
	cfg.scope = scope
	return cfg, nil
}
