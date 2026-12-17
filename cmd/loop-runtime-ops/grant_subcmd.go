// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/drill/postgresrestore"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/pgparametergrant"
)

const grantHelpText = `loop-runtime-ops grant — keep a privilege of a database role in place

USAGE:
  loop-runtime-ops grant parameter --parameter <name> --role <role>
                                   [--cluster <name>] [--namespace <ns>] [--context <ctx>]
                                   [--report-file <path>]

  Makes sure the role may SET the parameter on the CloudNativePG cluster: it checks
  has_parameter_privilege on the primary and runs GRANT SET ON PARAMETER only when the
  privilege is missing, then reads it back. psql runs as the superuser through the pod's
  exec subresource, so the account needs pods/exec in the cluster's namespace.

  The platform operator runs it as a Job for each PostgresParameterGrant.

  Prints a JSON result, {"result", "error"}, and also writes it to --report-file (a Job
  passes /dev/termination-log). result is present, granted, role_missing or failed. Exits
  0 when the role holds the privilege, 1 otherwise.
`

func runGrant(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, grantHelpText)
		return 1
	}
	switch args[0] {
	case "--help", "-h", "help":
		fmt.Print(grantHelpText)
		return 0
	case "parameter":
		return runGrantParameter(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown grant subcommand: %s\n\n%s", args[0], grantHelpText)
		return 1
	}
}

// grantFlags are the flags of `grant parameter`.
type grantFlags struct {
	parameter, role, cluster, namespace, kubeContext, reportFile string
}

func parseGrantFlags(args []string) (grantFlags, error) {
	var f grantFlags
	fs := flag.NewFlagSet("grant parameter", flag.ContinueOnError)
	fs.StringVar(&f.parameter, "parameter", "", "the configuration parameter (required)")
	fs.StringVar(&f.role, "role", "", "the role that may SET it (required)")
	fs.StringVar(&f.cluster, "cluster", "tenant-postgres-1", "CloudNativePG cluster")
	fs.StringVar(&f.namespace, "namespace", "loop-runtime-tenant-databases", "namespace of the cluster")
	fs.StringVar(&f.kubeContext, "context", "", "kubeconfig context (default: the current one)")
	fs.StringVar(&f.reportFile, "report-file", "", "also write the JSON result here")
	if err := fs.Parse(args); err != nil {
		return f, err
	}
	if f.parameter == "" || f.role == "" {
		return f, fmt.Errorf("--parameter and --role are required")
	}
	return f, nil
}

func runGrantParameter(args []string) int {
	f, err := parseGrantFlags(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "grant parameter: %v\n", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := restoreRESTConfig(f.kubeContext)
	if err != nil {
		fmt.Fprintf(os.Stderr, "grant parameter: %v\n", err)
		return 1
	}
	cluster, err := postgresrestore.NewKubeAPI(cfg, f.namespace, f.cluster)
	if err != nil {
		fmt.Fprintf(os.Stderr, "grant parameter: %v\n", err)
		return 1
	}
	return runGrantParameterOn(ctx, cluster, args)
}

// grantResult is what `grant parameter` prints and leaves in --report-file: the platform
// operator reads it from the Job's termination message.
type grantResult struct {
	Result string `json:"result"`
	Error  string `json:"error,omitempty"`
}

func runGrantParameterOn(ctx context.Context, cluster pgparametergrant.Cluster, args []string) int {
	f, err := parseGrantFlags(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "grant parameter: %v\n", err)
		return 1
	}
	result, err := pgparametergrant.Ensure(ctx, cluster, f.parameter, f.role)
	out := grantResult{Result: result}
	if err != nil {
		out.Error = err.Error()
	}
	raw, encodeErr := json.Marshal(out)
	if encodeErr != nil {
		fmt.Fprintf(os.Stderr, "grant parameter: encode the result: %v\n", encodeErr)
		return 1
	}
	fmt.Println(string(raw))
	if f.reportFile != "" {
		if writeErr := os.WriteFile(f.reportFile, raw, 0o600); writeErr != nil {
			fmt.Fprintf(os.Stderr, "grant parameter: write %s: %v\n", f.reportFile, writeErr)
			return 1
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "grant parameter: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "[grant parameter] %s may SET %s on %s (%s)\n", f.role, f.parameter, f.cluster, result)
	return 0
}
