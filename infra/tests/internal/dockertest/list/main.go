// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Command list prints, as a go test -run pattern, the tests of a package directory that need a
// Docker daemon (dockertest.Declared), or nothing when there are none:
//
//	go run ./internal/dockertest/list ./unit
package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/getloopscale/loop-runtime/infra/tests/internal/dockertest"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: list <package directory>")
		os.Exit(2)
	}
	names, err := dockertest.Declared(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "list:", err)
		os.Exit(1)
	}
	if len(names) > 0 {
		fmt.Printf("^(%s)$\n", strings.Join(names, "|"))
	}
}
