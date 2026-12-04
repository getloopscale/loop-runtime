// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors

// drill subcommand group — pure-logic pieces extracted from the drill/DR bash
// orchestrators (Track C of 2026-05-24-drill-consolidation-migration-plan).
// Only validation/arithmetic/shaping lives here; provisioning (pulumi/doctl/helm)
// stays in bash (ADR D1 no-shell-wrap).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/drill/cost"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/drill/postgresrestore"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/shellrun"
)

const drillHelpText = `loop-runtime-ops drill — pure-logic helpers for the drill/DR orchestrators

USAGE:
  loop-runtime-ops drill <subcommand> [flags]

SUBCOMMANDS:
  cost --start <ISO> --end <ISO>    Compute drill run cost + render markdown report
                                    (replaces the arithmetic half of dr/cost-report.sh;
                                    the --auto Pulumi-state read stays in bash)
  postgres-restore [--cluster <name>] [--namespace <ns>] [--context <ctx>] [--timeout <d>]
                                    Prove the platform's PostgreSQL recovers from its
                                    backups: write a marker, wait for its WAL to be
                                    archived, recover a temporary cluster from the bucket,
                                    compare, and delete the temporary cluster. Prints a
                                    JSON report; exits 1 when the recovery fails.
  tenant-database-restore --dir <path> [--cluster <name>] [--namespace <ns>] [--context <ctx>]
                                    Prove that one customer database restores to a past
                                    time: make a database, write a row, take the time,
                                    write another, restore to that time (restore
                                    database), check that only the first row is back and
                                    no other database changed, and drop it. Prints a JSON
                                    report; exits 1 when the restore is not what it should be.
`

func runDrill(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, drillHelpText)
		return 1
	}
	switch args[0] {
	case "--help", "-h", "help":
		fmt.Print(drillHelpText)
		return 0
	case "cost":
		return runDrillCost(args[1:])
	case "postgres-restore":
		return runDrillPostgresRestore(args[1:])
	case "tenant-database-restore":
		return runDrillTenantDatabaseRestore(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown drill subcommand: %s\n\n%s", args[0], drillHelpText)
		return 1
	}
}

// runDrillCost is the pure-logic cost report (replaces dr/cost-report.sh:106-159).
func runDrillCost(args []string) int {
	fs := flag.NewFlagSet("drill cost", flag.ContinueOnError)
	start := fs.String("start", "", "provision-start ISO timestamp (required)")
	end := fs.String("end", "", "teardown-end ISO timestamp (required)")
	output := fs.String("output", "", "write markdown to this file (default: stdout)")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if *start == "" || *end == "" {
		fmt.Fprintln(os.Stderr, "drill cost: --start AND --end required")
		return 1
	}
	rates := cost.DefaultRates()
	rep, err := cost.Compute(*start, *end, rates)
	if err != nil {
		fmt.Fprintf(os.Stderr, "drill cost: %v\n", err)
		return 1
	}
	md := rep.Markdown(rates)
	if *output != "" {
		if err := os.WriteFile(*output, []byte(md+"\n"), 0o644); err != nil { // #nosec G306 -- report artifact
			fmt.Fprintf(os.Stderr, "drill cost: write %s: %v\n", *output, err)
			return 5
		}
		fmt.Fprintf(os.Stderr, "[drill cost] report written: %s ($%.2f total)\n", *output, rep.CostTotal)
		return 0
	}
	fmt.Print(md)
	return 0
}

// runDrillPostgresRestore recovers a temporary cluster from the backups of a running one
// (internal/drill/postgresrestore) and reports what came back.
func runDrillPostgresRestore(args []string) int {
	fs := flag.NewFlagSet("drill postgres-restore", flag.ContinueOnError)
	cluster := fs.String("cluster", "platform-postgres", "CloudNativePG cluster to recover from")
	namespace := fs.String("namespace", "loop-runtime-data-plane", "namespace of the cluster")
	kubeContext := fs.String("context", "", "kubeconfig context (default: the current one)")
	timeout := fs.Duration("timeout", 10*time.Minute, "bound of each wait: WAL archive, and recovery")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	platform := postgresrestore.Kubectl{
		Runner: shellrun.NewDefault(), Context: *kubeContext, Namespace: *namespace, Cluster: *cluster,
	}
	report, err := postgresrestore.Run(ctx, platform, postgresrestore.Options{
		Timeout: *timeout, Poll: 5 * time.Second,
		RunID: time.Now().UTC().Format("20060102T150405.000000000Z"),
	})
	out, encodeErr := json.MarshalIndent(report, "", "  ")
	if encodeErr != nil {
		fmt.Fprintf(os.Stderr, "drill postgres-restore: encode the report: %v\n", encodeErr)
		return 1
	}
	fmt.Println(string(out))
	if err != nil {
		fmt.Fprintf(os.Stderr, "drill postgres-restore: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "[drill postgres-restore] %s recovered in %s (WAL archived in %s)\n",
		*cluster, report.RecoveryTime.Round(time.Second), report.ArchiveWait.Round(time.Second))
	return 0
}

// runDrillTenantDatabaseRestore proves restore database on a cluster of customer databases
// (internal/drill/postgresrestore, DrillDatabase).
func runDrillTenantDatabaseRestore(args []string) int {
	fs := flag.NewFlagSet("drill tenant-database-restore", flag.ContinueOnError)
	cluster := fs.String("cluster", "tenant-postgres-1", "CloudNativePG cluster of customer databases")
	namespace := fs.String("namespace", "loop-runtime-tenant-databases", "namespace of the cluster")
	kubeContext := fs.String("context", "", "kubeconfig context (default: the current one)")
	dir := fs.String("dir", "", "directory for the restore's dumps while the drill runs (required)")
	timeout := fs.Duration("timeout", 15*time.Minute, "bound of each wait: first backup, WAL archive, recovery")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if *dir == "" {
		fmt.Fprintln(os.Stderr, "drill tenant-database-restore: --dir is required")
		return 1
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "drill tenant-database-restore: create %s: %v\n", *dir, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	platform := postgresrestore.Kubectl{
		Runner: shellrun.NewDefault(), Context: *kubeContext, Namespace: *namespace, Cluster: *cluster,
	}
	report, err := postgresrestore.DrillDatabase(ctx, platform, postgresrestore.DatabaseDrillOptions{
		Dir: *dir, Timeout: *timeout, Poll: 5 * time.Second,
		RunID: strings.ToLower(time.Now().UTC().Format("20060102t150405z")),
	})
	out, encodeErr := json.MarshalIndent(report, "", "  ")
	if encodeErr != nil {
		fmt.Fprintf(os.Stderr, "drill tenant-database-restore: encode the report: %v\n", encodeErr)
		return 1
	}
	fmt.Println(string(out))
	if err != nil {
		fmt.Fprintf(os.Stderr, "drill tenant-database-restore: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "[drill tenant-database-restore] %s restored to %s in %s\n",
		report.Restore.Database, report.Restore.Target.Format(time.RFC3339), report.Restore.RecoveryTime.Round(time.Second))
	return 0
}
