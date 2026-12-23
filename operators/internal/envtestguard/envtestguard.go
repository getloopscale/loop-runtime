// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package envtestguard starts an envtest control plane that cannot outlive
// the test binary that started it.
//
// envtest starts kube-apiserver and etcd in process groups of their own and
// only stops them from Environment.Stop. A test binary that dies without
// running its cleanup (the panic of go test -timeout, SIGTERM, SIGKILL,
// os.Exit) leaves both running. Start closes that gap with a watchdog: a
// child process, in a process group of its own, that holds the read end of a
// pipe whose write end only the test binary holds. The kernel closes the
// write end when the test binary exits, whatever the cause; the watchdog then
// reads EOF and kills every process of the run.
//
// A process belongs to the run when it holds the run's memfd, which the test
// binary keeps open without close-on-exec so every child inherits it from the
// moment it is forked, or when its environment carries the run marker. The
// watchdog reports ready only after checking that it can inspect the test
// binary that way, so Start fails instead of running unguarded. If the
// watchdog dies first, the test binary kills the run itself and panics.
//
// Every envtest.Environment in this module starts through Start.
package envtestguard

import (
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Start arms the watchdog of this test binary, once, and then starts env.
// Callers still stop env as before; the watchdog only acts once the test
// binary is gone.
func Start(env *envtest.Environment) (*rest.Config, error) {
	if err := arm(); err != nil {
		return nil, err
	}
	return env.Start()
}
