// SPDX-License-Identifier: Apache-2.0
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
	"time"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/drill/postgresrestore"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/shellrun"
)

const restoreHelpText = `loop-runtime-ops restore — put data back from the backups

USAGE:
  loop-runtime-ops restore database --database <db_...> --target-time <RFC 3339> --dir <path>
                                    [--cluster <name>] [--namespace <ns>] [--context <ctx>]
                                    [--timeout <d>]

  Recovers a temporary cluster, <cluster>-restore, from the cluster's backups at the
  target time, copies the database out of it and replaces the running database with it.
  The cluster's roles are not touched: the customer keeps its password and blocked state.
  Two dumps are left in --dir: the database as it was (restoring it undoes this), and as
  it was restored. A failed restore puts the database back as it was. Prints a JSON
  report; exits 1 on failure.
`

func runRestore(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, restoreHelpText)
		return 1
	}
	switch args[0] {
	case "--help", "-h", "help":
		fmt.Print(restoreHelpText)
		return 0
	case "database":
		return runRestoreDatabase(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown restore subcommand: %s\n\n%s", args[0], restoreHelpText)
		return 1
	}
}

func runRestoreDatabase(args []string) int {
	fs := flag.NewFlagSet("restore database", flag.ContinueOnError)
	database := fs.String("database", "", "the customer database, db_<id> (required)")
	targetTime := fs.String("target-time", "", "the moment to go back to, RFC 3339 (required)")
	dir := fs.String("dir", "", "directory for the two dumps (required)")
	cluster := fs.String("cluster", "tenant-postgres-1", "CloudNativePG cluster that holds the database")
	namespace := fs.String("namespace", "loop-runtime-tenant-databases", "namespace of the cluster")
	kubeContext := fs.String("context", "", "kubeconfig context (default: the current one)")
	timeout := fs.Duration("timeout", 15*time.Minute, "bound of the recovery")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if *database == "" || *targetTime == "" || *dir == "" {
		fmt.Fprintln(os.Stderr, "restore database: --database, --target-time and --dir are required")
		return 1
	}
	target, err := time.Parse(time.RFC3339, *targetTime)
	if err != nil {
		fmt.Fprintf(os.Stderr, "restore database: --target-time: %v\n", err)
		return 1
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "restore database: create %s: %v\n", *dir, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	platform := postgresrestore.Kubectl{
		Runner: shellrun.NewDefault(), Context: *kubeContext, Namespace: *namespace, Cluster: *cluster,
	}
	report, err := postgresrestore.RestoreDatabase(ctx, platform, postgresrestore.DatabaseOptions{
		Database: *database, Target: target, Dir: *dir,
		Timeout: *timeout, Poll: 5 * time.Second,
		RunID: time.Now().UTC().Format("20060102T150405Z"),
	})
	out, encodeErr := json.MarshalIndent(report, "", "  ")
	if encodeErr != nil {
		fmt.Fprintf(os.Stderr, "restore database: encode the report: %v\n", encodeErr)
		return 1
	}
	fmt.Println(string(out))
	if err != nil {
		fmt.Fprintf(os.Stderr, "restore database: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "[restore database] %s on %s is back at %s (recovered in %s); as it was: %s\n",
		*database, *cluster, target.UTC().Format(time.RFC3339), report.RecoveryTime.Round(time.Second), report.BeforeDump)
	return 0
}
