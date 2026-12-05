// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/drill/postgresrestore"
)

const restoreHelpText = `loop-runtime-ops restore — put data back from the backups

USAGE:
  loop-runtime-ops restore database --database <db_...> --target-time <RFC 3339>
                                    [--cluster <name>] [--namespace <ns>] [--context <ctx>]
                                    [--timeout <d>] [--report-file <path>]

  Recovers a temporary cluster, <cluster>-restore, from the cluster's backups at the
  target time, copies the database out of it, pod to pod, into a new database closed to
  everyone else, gives that one the running database's owner, grants, limit and
  settings, and swaps the two names. The customer loses connections only during the
  swap; a restore that fails before it leaves the running database as it was. The
  cluster's roles are not touched: the customer keeps its password and blocked state.
  To undo a restore, restore again to a time before it.

  Talks to the Kubernetes API directly (no kubectl): the --context of the kubeconfig, or
  the pod's service account when it runs in a cluster.

  Prints a JSON result, {"reason", "error", "report"}, and also writes it to
  --report-file (a Job passes /dev/termination-log). reason is "" on success, or one of
  invalid_database, outside_window, no_database, interrupted_swap, failed. Exits 1 on
  failure.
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
	cluster := fs.String("cluster", "tenant-postgres-1", "CloudNativePG cluster that holds the database")
	namespace := fs.String("namespace", "loop-runtime-tenant-databases", "namespace of the cluster")
	kubeContext := fs.String("context", "", "kubeconfig context (default: the current one)")
	timeout := fs.Duration("timeout", 15*time.Minute, "bound of the recovery")
	reportFile := fs.String("report-file", "", "also write the JSON result here")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if *database == "" || *targetTime == "" {
		fmt.Fprintln(os.Stderr, "restore database: --database and --target-time are required")
		return 1
	}
	target, err := time.Parse(time.RFC3339, *targetTime)
	if err != nil {
		fmt.Fprintf(os.Stderr, "restore database: --target-time: %v\n", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := restoreRESTConfig(*kubeContext)
	if err != nil {
		fmt.Fprintf(os.Stderr, "restore database: %v\n", err)
		return 1
	}
	platform, err := postgresrestore.NewKubeAPI(cfg, *namespace, *cluster)
	if err != nil {
		fmt.Fprintf(os.Stderr, "restore database: %v\n", err)
		return 1
	}
	report, err := postgresrestore.RestoreDatabase(ctx, platform, postgresrestore.DatabaseOptions{
		Database: *database, Target: target, Timeout: *timeout, Poll: 5 * time.Second,
	})
	result := restoreResult{Reason: restoreReason(err), Report: report}
	if err != nil {
		result.Error = err.Error()
	}
	out, encodeErr := json.MarshalIndent(result, "", "  ")
	if encodeErr != nil {
		fmt.Fprintf(os.Stderr, "restore database: encode the result: %v\n", encodeErr)
		return 1
	}
	fmt.Println(string(out))
	if *reportFile != "" {
		if writeErr := os.WriteFile(*reportFile, out, 0o600); writeErr != nil {
			fmt.Fprintf(os.Stderr, "restore database: write %s: %v\n", *reportFile, writeErr)
			return 1
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "restore database: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "[restore database] %s on %s is back at %s (recovered in %s, closed for %s)\n",
		*database, *cluster, target.UTC().Format(time.RFC3339), report.RecoveryTime.Round(time.Second),
		report.SwapTime.Round(time.Millisecond))
	return 0
}

// restoreRESTConfig is the API server the restore talks to: the kubeconfig context when one
// is named, else the kubeconfig's current one, else the pod's own service account (the
// restore Job). The restore runs no kubectl; everything goes through the API.
func restoreRESTConfig(kubeContext string) (*rest.Config, error) {
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: kubeContext},
	).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load the Kubernetes client configuration: %w", err)
	}
	return cfg, nil
}

// restoreResult is what `restore database` prints and leaves in --report-file: the
// platform operator reads it from a Job's termination message.
type restoreResult struct {
	Reason string                         `json:"reason"`
	Error  string                         `json:"error,omitempty"`
	Report postgresrestore.DatabaseReport `json:"report"`
}

// restoreReason names a failure for a machine to act on: what the customer may change
// (another time, another database) apart from what an operator has to look at.
func restoreReason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, postgresrestore.ErrInvalidDatabase):
		return "invalid_database"
	case errors.Is(err, postgresrestore.ErrOutsideWindow):
		return "outside_window"
	case errors.Is(err, postgresrestore.ErrNoDatabase):
		return "no_database"
	case errors.Is(err, postgresrestore.ErrInterruptedSwap):
		return "interrupted_swap"
	default:
		return "failed"
	}
}
