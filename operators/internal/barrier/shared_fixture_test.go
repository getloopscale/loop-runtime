// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// killRound numbers the runs of TestAKilledMutantLeavesTheOthersWriting in one process
// (-count): each kills a fixture of its own.
var killRound atomic.Int64

// holdEnv makes TestSharedFixtureHoldsUntilKilled, in a process that joined the shared API
// server, say it is ready and wait to be killed.
const holdEnv = "BARRIER_FIXTURE_HOLD"

// TestSharedFixtureHoldsUntilKilled is the body of the process that
// TestAKilledMutantLeavesTheOthersWriting kills: it runs only in that process, which this
// package's test binary runs again with holdEnv set.
func TestSharedFixtureHoldsUntilKilled(t *testing.T) {
	if os.Getenv(holdEnv) == "" {
		return
	}
	// TestMain registered this process's webhooks and saw them called before this test ran.
	// Marked for cleanup: its finalize is one of the writes this process's webhooks select.
	if err := admin.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fixtureName("held"),
		Labels: map[string]string{testLabel: fixtureID, barrier.CleanupLabel: fixtureID}}}); err != nil {
		t.Fatal(err)
	}
	os.Stdout.WriteString("ready\n")
	select {}
}

// A mutant that dies in the middle, here by SIGKILL, leaves its webhooks registered on the
// shared API server, failing closed toward a server that is gone. They are narrowed to its own
// fixtures, so the writes of this process and of any other fixture still go through; and the
// parent's clean up removes its registrations and namespaces.
func TestAKilledMutantLeavesTheOthersWriting(t *testing.T) {
	if os.Getenv(sharedEnv) != "" || shared.Admin == "" {
		return // only the process that started the control plane runs it
	}
	ctx := context.Background()
	round := killRound.Add(1)
	id, otherID := fmt.Sprintf("k0r%d", round), fmt.Sprintf("k1r%d", round)
	spec := shared
	spec.FixtureID = id
	b, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-test.run=^TestSharedFixtureHoldsUntilKilled$", "-test.count=1") //nolint:gosec // G204: this package's own test binary
	cmd.Env = append(os.Environ(), sharedEnv+"="+string(b), holdEnv+"=1")
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ready := make(chan bool, 1)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			if sc.Text() == "ready" {
				ready <- true
				return
			}
		}
		ready <- false
	}()
	select {
	case ok := <-ready:
		if !ok {
			t.Fatal("the fixture process ended before it was ready")
		}
	case <-time.After(2 * time.Minute):
		t.Fatal("the fixture process was not ready within two minutes")
	}
	if err := cmd.Process.Signal(os.Kill); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()

	left := func() (hooks, namespaces []string) {
		hl := &admissionregistrationv1.ValidatingWebhookConfigurationList{}
		if err := admin.List(ctx, hl); err != nil {
			t.Fatal(err)
		}
		for _, h := range hl.Items {
			if strings.HasPrefix(h.Name, id+"-") {
				hooks = append(hooks, h.Name)
			}
		}
		nl := &corev1.NamespaceList{}
		if err := admin.List(ctx, nl); err != nil {
			t.Fatal(err)
		}
		for _, ns := range nl.Items {
			if strings.HasPrefix(ns.Name, id+"-") {
				namespaces = append(namespaces, ns.Name)
			}
		}
		return hooks, namespaces
	}
	if hooks, nss := left(); len(hooks) == 0 || len(nss) == 0 {
		t.Fatalf("the killed process left webhook configurations %v and namespaces %v, want some of each to clean up", hooks, nss)
	}
	// Its webhooks are still registered, toward a dead server: the others' writes go through.
	mine := environment(t, "after-kill")
	if _, err := writer(t, mine).Create(ctx, configMap(mine, "written")); err != nil {
		t.Errorf("this process's write, with the killed process's webhooks registered: %v", err)
	}
	other := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: otherID + "-other", Labels: map[string]string{testLabel: otherID}}}
	if err := admin.Create(ctx, other); err != nil {
		t.Fatalf("another fixture's namespace, with the killed process's webhooks registered: %v", err)
	}
	t.Cleanup(func() { _ = removeFixture(context.Background(), otherID) })
	if err := admin.Create(ctx, configMap(other.Name, "written")); err != nil {
		t.Errorf("another fixture's write, with the killed process's webhooks registered: %v", err)
	}
	if err := removeFixture(ctx, id); err != nil {
		t.Fatal(err)
	}
	if hooks, nss := left(); len(hooks) != 0 || len(nss) != 0 {
		t.Errorf("after the clean up, the killed process still has webhook configurations %v and namespaces %v", hooks, nss)
	}
}
