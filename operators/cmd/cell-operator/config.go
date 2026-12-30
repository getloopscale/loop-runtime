// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// ControllerDeliveryAgent is the cell's delivery agent. The cell operator that applies
// the releases runs from the same binary under another ServiceAccount.
const ControllerDeliveryAgent = "delivery-agent"

// ControllerBarrierServer serves the cell's barrier, cleanup admission and namespace exclusion
// webhooks (barrierserver, #1296).
const ControllerBarrierServer = "barrier-server"

// ControllerPausedResponder answers every request the routers send for a paused app
// (pausedpage). It holds no credentials and reads no API.
const ControllerPausedResponder = "paused-responder"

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
	pausedAddr        string
	cellID            string
	gatewayURL        string
	credentialsDir    string
	platformNamespace string
	batch             int
	pollInterval      time.Duration
	maxBackoff        time.Duration
	statusInterval    time.Duration
	replyAttempts     int
	requestTimeout    time.Duration
	maxClaimBytes     int64
	healthProbeAddr   string
	metricsAddr       string

	// The release operator's route probe (B27): the cell's router pods and how many answers
	// in a row from an instance prove its route.
	routerNamespace string
	routerSelector  string
	routerPort      string
	// routerPreviewPort and routerPreviewTLSOption: the routers' preview entry point and the
	// TLSOption its twins name (#1967). An empty port derives no twin.
	routerPreviewPort      string
	routerPreviewTLSOption string
	routeProbeAnswers      int

	// The barrier server's settings.
	operator        string
	controllers     []string
	systemCreators  []string
	exclusionSystem []string
	startupNS       []string
	webhookAddr     string
	tlsDir          string
}

// The barrier server's serving key pair, as a kubernetes.io/tls Secret holds it.
func (c config) tlsCertFile() string { return filepath.Join(c.tlsDir, certFileName) }
func (c config) tlsKeyFile() string  { return filepath.Join(c.tlsDir, keyFileName) }

// operatorSubject is the ServiceAccount of a username of the form
// system:serviceaccount:<namespace>:<name>, as the hold of a namespace binds it.
func operatorSubject(username string) (rbacv1.Subject, error) {
	rest, ok := strings.CutPrefix(username, "system:serviceaccount:")
	ns, name, found := strings.Cut(rest, ":")
	if !ok || !found || ns == "" || name == "" || strings.Contains(name, ":") {
		return rbacv1.Subject{}, fmt.Errorf("%w: --operator %q is not a ServiceAccount username (system:serviceaccount:<namespace>:<name>)", errInvalidSetting, username)
	}
	return rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: name, Namespace: ns}, nil
}

// listFlag is a comma separated list (usernames, namespaces).
type listFlag struct{ items *[]string }

func (f listFlag) String() string {
	if f.items == nil {
		return ""
	}
	return strings.Join(*f.items, ",")
}

func (f listFlag) Set(v string) error {
	*f.items = nil
	for _, u := range strings.Split(v, ",") {
		if u = strings.TrimSpace(u); u != "" {
			*f.items = append(*f.items, u)
		}
	}
	return nil
}

func (c config) certFile() string     { return filepath.Join(c.credentialsDir, certFileName) }
func (c config) keyFile() string      { return filepath.Join(c.credentialsDir, keyFileName) }
func (c config) serverCAFile() string { return filepath.Join(c.credentialsDir, serverCAFileName) }

// loadConfig reads the flags and refuses to start without what the controller needs.
func loadConfig(args []string) (config, error) {
	var cfg config
	fs := flag.NewFlagSet("cell-operator", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&cfg.controller, "controller", "", "The controller this process runs: "+ControllerDeliveryAgent+", "+ControllerBarrierServer+", "+ControllerPausedResponder+" or "+ControllerReleaseOperator+".")
	fs.StringVar(&cfg.pausedAddr, "paused-bind-address", ":8080", "Paused responder: the address the paused page is served on.")
	fs.StringVar(&cfg.cellID, "cell-id", "", "The cell this process runs in, as its certificate names it.")
	fs.StringVar(&cfg.gatewayURL, "gateway-url", "", "The https URL of the API's cell gateway, without a path.")
	fs.StringVar(&cfg.credentialsDir, "credentials-dir", "", "Directory holding the cell's "+certFileName+" and "+keyFileName+" and the gateway CA bundle "+serverCAFileName+".")
	fs.StringVar(&cfg.platformNamespace, "platform-namespace", "loop-runtime-system", "Namespace of the cell's EnvironmentRegistrations and of the leader election lease.")
	fs.IntVar(&cfg.batch, "batch", 16, "How many commands one claim asks for.")
	fs.DurationVar(&cfg.pollInterval, "poll-interval", 5*time.Second, "Pause after a claim that brought fewer commands than the batch.")
	fs.DurationVar(&cfg.maxBackoff, "max-backoff", time.Minute, "Longest pause after failed claims.")
	fs.DurationVar(&cfg.statusInterval, "status-interval", 10*time.Second, "Pause between two reports of every release's status.")
	fs.IntVar(&cfg.replyAttempts, "reply-attempts", 3, "How many times one reply is sent while its outcome is unknown.")
	fs.DurationVar(&cfg.requestTimeout, "request-timeout", 30*time.Second, "Bound of one request to the gateway, its answer included, and of each request of the delivery agent and the status reporter to the API server.")
	fs.Int64Var(&cfg.maxClaimBytes, "max-claim-bytes", 32<<20, "Largest answer to a claim the agent reads.")
	fs.StringVar(&cfg.healthProbeAddr, "health-probe-bind-address", ":8081", "The address the health probe endpoint binds to.")
	fs.StringVar(&cfg.metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to; 0 disables it.")
	fs.StringVar(&cfg.routerNamespace, "router-namespace", "traefik", "Release operator: namespace of the cell's router pods, which the route probe asks.")
	fs.StringVar(&cfg.routerSelector, "router-selector", "app.kubernetes.io/name=traefik", "Release operator: label selector of the cell's router pods.")
	fs.StringVar(&cfg.routerPort, "router-port", "8443", "Release operator: the routers' websecure container port, which the route probe asks through a port forward.")
	fs.StringVar(&cfg.routerPreviewPort, "router-preview-port", "", "Release operator: the routers' container port of their preview entry point, where the route probe asks a candidate server's twin; empty derives no twin, for routers that have no such entry point.")
	fs.StringVar(&cfg.routerPreviewTLSOption, "router-preview-tls-option", "preview", "Release operator: the TLSOption, in --router-namespace, that a candidate's twin names: one with no client authentication, since the probe sends no client certificate.")
	fs.IntVar(&cfg.routeProbeAnswers, "route-probe-answers", 3, "Release operator: answers in a row, per router pod and host, from a server's instance that prove its route.")
	cfg.systemCreators = slices.Clone(barrier.SystemCreators)
	fs.StringVar(&cfg.operator, "operator", "", "Barrier server and release operator: the username of the cell operator, whose writes the barrier fences and whom the hold of each namespace of an environment binds.")
	fs.Var(listFlag{&cfg.controllers}, "fenced-controllers", "Barrier server: comma separated usernames of the controllers fenced like the operator in the environments' namespaces.")
	fs.Var(listFlag{&cfg.systemCreators}, "system-creators", "Barrier server: comma separated usernames that create in every new namespace with no owner.")
	fs.Var(listFlag{&cfg.exclusionSystem}, "exclusion-system", "Barrier server: comma separated control plane usernames the namespace exclusion lets create in an environment's namespace.")
	cfg.startupNS = []string{"cert-manager"}
	fs.Var(listFlag{&cfg.startupNS}, "startup-namespaces", "Barrier server: comma separated namespaces of what the server needs to start or renew its key pair, exempt from its registrations.")
	fs.StringVar(&cfg.webhookAddr, "webhook-bind-address", ":9443", "Barrier server: the address the webhooks are served on, over TLS.")
	fs.StringVar(&cfg.tlsDir, "tls-dir", "", "Barrier server: directory holding the serving "+certFileName+" and "+keyFileName+".")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	if fs.NArg() > 0 {
		return config{}, fmt.Errorf("%w: unexpected arguments %q", errInvalidSetting, fs.Args())
	}
	switch cfg.controller {
	case ControllerDeliveryAgent:
	case ControllerBarrierServer:
		return cfg, cfg.validateBarrierServer()
	case ControllerPausedResponder:
		if cfg.pausedAddr == "" || cfg.healthProbeAddr == "" {
			return config{}, fmt.Errorf("%w: --paused-bind-address and --health-probe-bind-address are required", errInvalidSetting)
		}
		return cfg, nil
	case ControllerReleaseOperator:
		return cfg, cfg.validateReleaseOperator()
	default:
		return config{}, fmt.Errorf("%w: --controller %q: the controllers are %q, %q, %q and %q", errInvalidSetting, cfg.controller,
			ControllerDeliveryAgent, ControllerBarrierServer, ControllerPausedResponder, ControllerReleaseOperator)
	}
	for name, value := range map[string]string{
		"--cell-id": cfg.cellID, "--gateway-url": cfg.gatewayURL, "--credentials-dir": cfg.credentialsDir, "--platform-namespace": cfg.platformNamespace,
	} {
		if value == "" {
			return config{}, fmt.Errorf("%w: %s is required", errInvalidSetting, name)
		}
	}
	// The gateway refuses a claim above its max batch, which is at most 1000.
	if cfg.batch < 1 || cfg.batch > 1000 {
		return config{}, fmt.Errorf("%w: --batch %d is outside 1 to 1000", errInvalidSetting, cfg.batch)
	}
	if cfg.statusInterval <= 0 {
		return config{}, fmt.Errorf("%w: --status-interval %s is not above 0", errInvalidSetting, cfg.statusInterval)
	}
	if cfg.requestTimeout <= 0 {
		return config{}, fmt.Errorf("%w: --request-timeout %s is not above 0", errInvalidSetting, cfg.requestTimeout)
	}
	return cfg, nil
}

func (c config) validateBarrierServer() error {
	for name, value := range map[string]string{
		"--operator": c.operator, "--tls-dir": c.tlsDir, "--platform-namespace": c.platformNamespace, "--webhook-bind-address": c.webhookAddr,
	} {
		if value == "" {
			return fmt.Errorf("%w: %s is required", errInvalidSetting, name)
		}
	}
	if len(c.systemCreators) == 0 {
		return fmt.Errorf("%w: --system-creators is required", errInvalidSetting)
	}
	return nil
}

func (c config) validateReleaseOperator() error {
	for name, value := range map[string]string{
		"--platform-namespace": c.platformNamespace, "--router-namespace": c.routerNamespace, "--router-selector": c.routerSelector, "--router-port": c.routerPort,
	} {
		if value == "" {
			return fmt.Errorf("%w: %s is required", errInvalidSetting, name)
		}
	}
	// A twin names the TLSOption, and PreviewTwins refuses one without it: the operator would
	// stall every candidate on an invalid snapshot rather than fail here.
	if c.routerPreviewPort != "" && c.routerPreviewTLSOption == "" {
		return fmt.Errorf("%w: --router-preview-port %s needs --router-preview-tls-option", errInvalidSetting, c.routerPreviewPort)
	}
	if c.routeProbeAnswers < 1 {
		return fmt.Errorf("%w: --route-probe-answers %d is not above 0", errInvalidSetting, c.routeProbeAnswers)
	}
	if _, err := operatorSubject(c.operator); err != nil {
		return err
	}
	if c.requestTimeout <= 0 {
		return fmt.Errorf("%w: --request-timeout %s is not above 0", errInvalidSetting, c.requestTimeout)
	}
	return nil
}
