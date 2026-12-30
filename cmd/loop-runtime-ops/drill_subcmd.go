// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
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

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/drill/gitearestore"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/drill/openbaorestore"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/drill/postgresrestore"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/shellrun"
)

const drillHelpText = `loop-runtime-ops drill — pure-logic helpers for the drill/DR orchestrators

USAGE:
  loop-runtime-ops drill <subcommand> [flags]

SUBCOMMANDS:
  postgres-restore [--cluster <name>] [--namespace <ns>] [--context <ctx>] [--timeout <d>] [--kube-api] [--seed-control] [--require-control]
                                    Prove the platform's PostgreSQL recovers from its
                                    backups: write a marker, wait for its WAL to be
                                    archived, recover a temporary cluster from the bucket,
                                    compare, and delete the temporary cluster. Prints a
                                    JSON report; exits 1 when the recovery fails.
  tenant-database-restore [--cluster <name>] [--namespace <ns>] [--context <ctx>]
                                    Prove that one customer database restores to a past
                                    time: make a database shaped like a customer's, write
                                    a row, take the time, write another, restore to that
                                    time (restore database), check that only the first row
                                    is back, that the database kept its owner, grants,
                                    limit and settings, and that no other database
                                    changed, and drop it. Prints a JSON
                                    report; exits 1 when the restore is not what it should be.
  openbao-restore [--context <ctx>] [--namespace <ns>] [--init-file <path>] [--timeout <d>]
                                    Prove OpenBao restores from the snapshots its CronJob
                                    uploads: write a marker secret, run the CronJob once,
                                    restore the snapshot it uploaded into a scratch server
                                    that unseals with the same seal, read the marker back,
                                    and delete the scratch server. Lists the bucket with the
                                    shell's AWS configuration; the scratch server downloads
                                    the snapshot itself as the ServiceAccount
                                    openbao-restore-drill and checks it against its
                                    SHA256SUMS. Prints a JSON report; exits 1 when the
                                    marker does not come back.
  gitea-restore [--context <ctx>] [--snapshot-files <dir>] [--timeout <d>]
                                    Prove Gitea's repositories restore from its Velero
                                    backup: make a marker repository, take the backup of
                                    the nightly schedule, delete the marker, restore the
                                    volume's snapshot into a scratch namespace, check every
                                    repository (git fsck, gitea doctor), read the marker
                                    back, and delete the copy. The database half is a
                                    pg_dump, where production restores RDS to a point in
                                    time. --snapshot-files is the AWS emulator's snapshot
                                    directory. Prints a JSON report; exits 1 when the
                                    marker does not come back.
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
	case "postgres-restore":
		return runDrillPostgresRestore(args[1:])
	case "tenant-database-restore":
		return runDrillTenantDatabaseRestore(args[1:])
	case "openbao-restore":
		return runDrillOpenBaoRestore(args[1:])
	case "gitea-restore":
		return runDrillGiteaRestore(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown drill subcommand: %s\n\n%s", args[0], drillHelpText)
		return 1
	}
}

// runDrillPostgresRestore recovers a temporary cluster from the backups of a running one
// (internal/drill/postgresrestore) and reports what came back.
func runDrillPostgresRestore(args []string) int {
	fs := flag.NewFlagSet("drill postgres-restore", flag.ContinueOnError)
	cluster := fs.String("cluster", "platform-postgres", "CloudNativePG cluster to recover from")
	namespace := fs.String("namespace", "loop-runtime-data-plane", "namespace of the cluster")
	kubeContext := fs.String("context", "", "kubeconfig context (default: the current one)")
	timeout := fs.Duration("timeout", 10*time.Minute, "bound of each wait: WAL archive, and recovery")
	kubeAPI := fs.Bool("kube-api", false, "talk to the Kubernetes API directly instead of through kubectl (in a Job's image, which has no kubectl)")
	seed := fs.Bool("seed-control", false, "only write a marker row, for the next base backup to hold, and exit")
	requireControl := fs.Bool("require-control", false, "fail when no marker row predates the latest base backup")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var platform postgresrestore.Platform = postgresrestore.Kubectl{
		Runner: shellrun.NewDefault(), Context: *kubeContext, Namespace: *namespace, Cluster: *cluster,
	}
	if *kubeAPI {
		cfg, err := restoreRESTConfig(*kubeContext)
		if err != nil {
			fmt.Fprintf(os.Stderr, "drill postgres-restore: %v\n", err)
			return 1
		}
		if platform, err = postgresrestore.NewKubeAPI(cfg, *namespace, *cluster); err != nil {
			fmt.Fprintf(os.Stderr, "drill postgres-restore: %v\n", err)
			return 1
		}
	}
	runID := time.Now().UTC().Format("20060102T150405.000000000Z")
	if *seed {
		if err := postgresrestore.Seed(ctx, platform, "control-"+runID); err != nil {
			fmt.Fprintf(os.Stderr, "drill postgres-restore: %v\n", err)
			return 1
		}
		fmt.Fprintf(os.Stderr, "[drill postgres-restore] wrote control row control-%s on %s; the next base backup holds it\n", runID, *cluster)
		return 0
	}
	report, err := postgresrestore.Run(ctx, platform, postgresrestore.Options{
		Timeout: *timeout, Poll: 5 * time.Second, RunID: runID, RequireControl: *requireControl,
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
	// The recovery time is the RTO this drill measured: from creating the recovered cluster to
	// its being healthy, with the rows from before the base and the marker after it checked.
	fmt.Fprintf(os.Stderr, "[drill postgres-restore] RTO %s: base backup started %s, %s control rows, marker %s replayed from WAL %s\n",
		report.RecoveryTime.Round(time.Second), report.BaseBackupStart.Format(time.RFC3339), report.ControlRows, report.RunID, report.Segment)
	return 0
}

// runDrillTenantDatabaseRestore proves restore database on a cluster of customer databases
// (internal/drill/postgresrestore, DrillDatabase).
func runDrillTenantDatabaseRestore(args []string) int {
	fs := flag.NewFlagSet("drill tenant-database-restore", flag.ContinueOnError)
	cluster := fs.String("cluster", "tenant-postgres-1", "CloudNativePG cluster of customer databases")
	namespace := fs.String("namespace", "loop-runtime-tenant-databases", "namespace of the cluster")
	kubeContext := fs.String("context", "", "kubeconfig context (default: the current one)")
	timeout := fs.Duration("timeout", 15*time.Minute, "bound of each wait: first backup, WAL archive, recovery")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	platform := postgresrestore.Kubectl{
		Runner: shellrun.NewDefault(), Context: *kubeContext, Namespace: *namespace, Cluster: *cluster,
	}
	report, err := postgresrestore.DrillDatabase(ctx, platform, postgresrestore.DatabaseDrillOptions{
		Timeout: *timeout, Poll: 5 * time.Second,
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
	fmt.Fprintf(os.Stderr, "[drill tenant-database-restore] %s restored to %s in %s, closed for %s\n",
		report.Restore.Database, report.Restore.Target.Format(time.RFC3339), report.Restore.RecoveryTime.Round(time.Second),
		report.Restore.SwapTime.Round(time.Millisecond))
	return 0
}

// runDrillOpenBaoRestore restores OpenBao's newest snapshot into a scratch server
// (internal/drill/openbaorestore) and reports whether the marker came back.
func runDrillOpenBaoRestore(args []string) int {
	fs := flag.NewFlagSet("drill openbao-restore", flag.ContinueOnError)
	kubeContext := fs.String("context", "", "kubeconfig context of the secrets cluster (default: the current one)")
	namespace := fs.String("namespace", "secrets-system", "namespace of OpenBao and its snapshot CronJob")
	pod := fs.String("pod", "openbao-0", "running OpenBao pod the marker is written to")
	initFile := fs.String("init-file", "/var/lib/loop-runtime-staging/openbao-init.json", "the vault's init output, whose root_token reads and writes the marker")
	timeout := fs.Duration("timeout", 10*time.Minute, "bound of each wait: the snapshot Job, the scratch server, the restore")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	raw, err := os.ReadFile(*initFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "drill openbao-restore: read %s: %v\n", *initFile, err)
		return 1
	}
	var initOut struct {
		RootToken string `json:"root_token"`
	}
	if err := json.Unmarshal(raw, &initOut); err != nil || initOut.RootToken == "" {
		fmt.Fprintf(os.Stderr, "drill openbao-restore: %s holds no root_token\n", *initFile)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	platform := openbaorestore.Kubectl{
		Context: *kubeContext, Namespace: *namespace,
		ConfigMap: "openbao-config", ConfigKey: "extraconfig-from-values.hcl", CronJob: "openbao-snapshot",
	}
	image, err := platform.Image(ctx, *pod)
	if err != nil || image == "" {
		fmt.Fprintf(os.Stderr, "drill openbao-restore: read the image of %s: %v\n", *pod, err)
		return 1
	}
	report, err := openbaorestore.Run(ctx, platform, openbaorestore.Options{
		Pod: *pod, RootToken: initOut.RootToken, Image: image,
		Timeout: *timeout, Poll: 2 * time.Second,
		RunID: time.Now().UTC().Format("20060102T150405.000000000Z"),
	})
	out, encodeErr := json.MarshalIndent(report, "", "  ")
	if encodeErr != nil {
		fmt.Fprintf(os.Stderr, "drill openbao-restore: encode the report: %v\n", encodeErr)
		return 1
	}
	fmt.Println(string(out))
	if err != nil {
		fmt.Fprintf(os.Stderr, "drill openbao-restore: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "[drill openbao-restore] marker %s restored from %s in %s (snapshot taken in %s)\n",
		report.RunID, report.Snapshot, report.RestoreTime.Round(time.Second), report.SnapshotWait.Round(time.Second))
	return 0
}

// runDrillGiteaRestore restores Gitea's volume from a Velero backup into a scratch namespace
// (internal/drill/gitearestore) and reports whether the marker repository came back.
func runDrillGiteaRestore(args []string) int {
	fs := flag.NewFlagSet("drill gitea-restore", flag.ContinueOnError)
	kubeContext := fs.String("context", "", "kubeconfig context of the core cluster (default: the current one)")
	namespace := fs.String("namespace", "loop-runtime-system", "namespace of Gitea")
	veleroNamespace := fs.String("velero-namespace", "velero-system", "namespace of Velero")
	schedule := fs.String("schedule", "velero-loop-runtime-gitea-backup", "Velero schedule whose backup the drill takes")
	postgresImage := fs.String("postgres-image", gitearestore.PostgresImageDefault, "image of pg_dump and of the scratch database, no older than Gitea's database")
	snapshotFiles := fs.String("snapshot-files", "", "directory the AWS emulator writes EBS snapshots to; empty on AWS")
	timeout := fs.Duration("timeout", 10*time.Minute, "bound of each wait: the backup, the restore, the scratch pod")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	platform := gitearestore.Kubectl{
		Context: *kubeContext, Namespace: *namespace, Deployment: "gitea", Claim: "gitea-shared-storage", AdminSecret: "gitea-admin",
		VeleroNamespace: *veleroNamespace, Schedule: *schedule, PostgresImage: *postgresImage, SnapshotFiles: *snapshotFiles,
	}
	owner, err := platform.Owner(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "drill gitea-restore: %v\n", err)
		return 1
	}
	report, err := gitearestore.Run(ctx, platform, gitearestore.Options{
		Owner: owner, Timeout: *timeout, RunID: time.Now().UTC().Format("20060102t150405"),
	})
	out, encodeErr := json.MarshalIndent(report, "", "  ")
	if encodeErr != nil {
		fmt.Fprintf(os.Stderr, "drill gitea-restore: encode the report: %v\n", encodeErr)
		return 1
	}
	fmt.Println(string(out))
	if err != nil {
		fmt.Fprintf(os.Stderr, "drill gitea-restore: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "[drill gitea-restore] %s restored with %d repositories checked, in %s (backup in %s)\n",
		report.Marker, report.Repositories, report.RestoreTime.Round(time.Second), report.BackupTime.Round(time.Second))
	return 0
}
