// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Command build-object copies one file between a build step and the object
// store. The clone step fetches the staged source archive with it, and the
// cache steps save and restore the dependency cache. It replaced the MinIO
// client, mc, which is AGPL-3.0 (#1283).
//
//	build-object get --bucket <bucket> --key <key> --file <path>
//	build-object put --bucket <bucket> --key <key> --file <path>
//	build-object --self-check
//
// It signs with the AWS credential chain of api/internal/objectstore, the one
// the API uses: the AWS_ACCESS_KEY_ID pair from the environment, the shared
// credentials file, then the role of the pod (IRSA web identity, the container
// credentials endpoint, instance metadata). The endpoint is AWS_ENDPOINT_URL_S3,
// else AWS_ENDPOINT_URL, else Amazon S3 in AWS_REGION. Nothing in it is specific
// to one store.
//
// Exit codes: 0 done, 1 failed, 2 usage, 3 the object does not exist (a get
// only; the cache restore reads it as a miss).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/objectstore"
)

const (
	exitFailure  = 1
	exitUsage    = 2
	exitNotFound = 3

	// transferTimeout bounds one copy. The steps that call it have their own
	// deadlines (activeDeadlineSeconds); this one makes a hung store an error
	// the step can log instead of a pod the deadline kills.
	transferTimeout = 5 * time.Minute
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "--self-check" {
		if err := selfCheck(); err != nil {
			_, _ = fmt.Fprintf(stderr, "build-object: self-check failed: %v\n", err)
			return exitFailure
		}
		_, _ = fmt.Fprintln(stdout, "build-object: self-check passed")
		return 0
	}
	if len(args) == 0 || (args[0] != "get" && args[0] != "put") {
		_, _ = fmt.Fprintln(stderr, "usage: build-object get|put --bucket <bucket> --key <key> --file <path>, or build-object --self-check")
		return exitUsage
	}
	command := args[0]
	flags := flag.NewFlagSet("build-object "+command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	bucket := flags.String("bucket", "", "bucket of the object")
	key := flags.String("key", "", "key of the object")
	file := flags.String("file", "", "local file to read (put) or write (get)")
	if err := flags.Parse(args[1:]); err != nil {
		return exitUsage
	}
	if *bucket == "" || *key == "" || *file == "" || flags.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "build-object %s: --bucket, --key and --file are all required\n", command)
		return exitUsage
	}

	store, err := objectstore.NewAWSS3Store("")
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "build-object: %v\n", err)
		return exitFailure
	}
	ctx, cancel := context.WithTimeout(context.Background(), transferTimeout)
	defer cancel()
	return transfer(ctx, store, command, *bucket, *key, *file, stdout, stderr)
}

// objectStore is what build-object needs of objectstore.S3Store.
type objectStore interface {
	Upload(ctx context.Context, bucket, key string, data io.Reader) error
	Open(ctx context.Context, bucket, key string) (io.ReadCloser, error)
}

func transfer(ctx context.Context, store objectStore, command, bucket, key, file string, stdout, stderr io.Writer) int {
	var n int64
	var err error
	if command == "put" {
		n, err = put(ctx, store, bucket, key, file)
	} else {
		n, err = get(ctx, store, bucket, key, file)
	}
	switch {
	case err == nil:
		_, _ = fmt.Fprintf(stdout, "build-object: %s %s/%s: %d bytes\n", command, bucket, key, n)
		return 0
	case command == "get" && objectstore.IsNotFound(err):
		_, _ = fmt.Fprintf(stderr, "build-object: %s/%s does not exist\n", bucket, key)
		return exitNotFound
	default:
		_, _ = fmt.Fprintf(stderr, "build-object: %s %s/%s: %v\n", command, bucket, key, err)
		return exitFailure
	}
}

func put(ctx context.Context, store objectStore, bucket, key, file string) (int64, error) {
	// #nosec G304 -- the build step names the file it wrote.
	f, err := os.Open(file)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", file, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat %s: %w", file, err)
	}
	if err := store.Upload(ctx, bucket, key, f); err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// get writes the object next to file and renames it into place, so a failed
// or interrupted copy never leaves a partial file under the name a later
// command reads.
func get(ctx context.Context, store objectStore, bucket, key, file string) (int64, error) {
	body, err := store.Open(ctx, bucket, key)
	if err != nil {
		return 0, err
	}
	defer func() { _ = body.Close() }()
	tmp, err := os.CreateTemp(filepath.Dir(file), ".build-object-*")
	if err != nil {
		return 0, fmt.Errorf("create a file next to %s: %w", file, err)
	}
	n, copyErr := io.Copy(tmp, body)
	closeErr := tmp.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		_ = os.Remove(tmp.Name())
		return 0, fmt.Errorf("download to %s: %w", file, err)
	}
	if err := os.Rename(tmp.Name(), file); err != nil {
		_ = os.Remove(tmp.Name())
		return 0, fmt.Errorf("move the download to %s: %w", file, err)
	}
	return n, nil
}
