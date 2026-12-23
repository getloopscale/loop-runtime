// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build eks

// Package ekstest proves on a real EKS cell what the kind cell cannot: the kubelet, the VPC CNI
// and its NetworkPolicy agent, the audit log and the API server of the version preprod runs.
// It runs from the preprod runner inside the VPC, built with `go test -c -tags=eks` in operators/.
//
// It reads:
//
//	KUBECONFIG          the kubeconfig with the preprod contexts
//	EKS_CELL_CONTEXT    the context of the cell under test (required)
//	EKS_CORE_CONTEXT    the context of the core cluster, for the items that need it
//	EKS_EVIDENCE_DIR    where each item writes <item>.json and its raw files under <item>/ (required)
//	EKS_COMMIT          the full commit of loop-runtime under test (required)
//
// Every item records its checks with what it observed, as raw data, and writes its evidence
// even when it fails. TestMain writes summary.json after the run and exits non-zero when an
// item failed or wrote no evidence. Everything an item creates lives in namespaces labelled
// with the run, which the item deletes and waits out: an item that leaves one behind fails.
package ekstest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// runLabel marks every namespace of one run.
const runLabel = "ekstest.runtime.getloopscale.com/run"

var (
	cellCfg     *rest.Config
	cell        kubernetes.Interface
	cellInfo    clusterInfo
	evidenceDir string
	commit      string
	runID       string

	itemsMu sync.Mutex
	items   = map[string]*recorder{}
)

// clusterInfo names the cluster an item ran against.
type clusterInfo struct {
	Context       string `json:"context"`
	Server        string `json:"server"`
	ServerVersion string `json:"server_version"`
}

func TestMain(m *testing.M) {
	if err := setup(); err != nil {
		fmt.Fprintln(os.Stderr, "ekstest:", err)
		os.Exit(1)
	}
	code := m.Run()
	if err := writeSummary(); err != nil {
		fmt.Fprintln(os.Stderr, "ekstest:", err)
		code = 1
	}
	os.Exit(code)
}

func setup() error {
	evidenceDir = os.Getenv("EKS_EVIDENCE_DIR")
	if evidenceDir == "" {
		return errors.New("EKS_EVIDENCE_DIR is not set: the proof keeps no evidence without it")
	}
	if err := os.MkdirAll(evidenceDir, 0o755); err != nil {
		return err
	}
	commit = os.Getenv("EKS_COMMIT")
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(commit) {
		return fmt.Errorf("EKS_COMMIT %q is not a full commit", commit)
	}
	cellContext := os.Getenv("EKS_CELL_CONTEXT")
	if cellContext == "" {
		return errors.New("EKS_CELL_CONTEXT is not set")
	}
	var err error
	if cellCfg, err = contextConfig(cellContext); err != nil {
		return err
	}
	if cell, err = kubernetes.NewForConfig(cellCfg); err != nil {
		return err
	}
	v, err := cell.Discovery().ServerVersion()
	if err != nil {
		return fmt.Errorf("the version of the cell %s: %w", cellContext, err)
	}
	cellInfo = clusterInfo{Context: cellContext, Server: cellCfg.Host, ServerVersion: v.GitVersion}
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	runID = hex.EncodeToString(b)
	return nil
}

// contextConfig is the client configuration of a context of KUBECONFIG.
func contextConfig(name string) (*rest.Config, error) {
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{CurrentContext: name}).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("context %s of KUBECONFIG: %w", name, err)
	}
	return cfg, nil
}

// coreConfig is the client configuration of the core cluster, for an item that needs it.
func coreConfig(t *testing.T) *rest.Config {
	t.Helper()
	name := os.Getenv("EKS_CORE_CONTEXT")
	if name == "" {
		t.Fatal("EKS_CORE_CONTEXT is not set")
	}
	cfg, err := contextConfig(name)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// check is one observation of an item: what was checked, whether it held, and the raw data
// it was decided on.
type check struct {
	Name     string `json:"name"`
	Passed   bool   `json:"passed"`
	Observed any    `json:"observed"`
}

// evidence is what an item writes to <item>.json.
type evidence struct {
	Item      string      `json:"item"`
	Commit    string      `json:"commit"`
	Cluster   clusterInfo `json:"cluster"`
	StartedAt time.Time   `json:"started_at"`
	EndedAt   time.Time   `json:"ended_at"`
	Passed    bool        `json:"passed"`
	Checks    []check     `json:"checks"`
	Artifacts []string    `json:"artifacts"`
}

// recorder keeps the evidence of one item and writes it when the item's test ends.
type recorder struct {
	t       *testing.T
	mu      sync.Mutex
	ev      evidence
	written bool
}

var itemName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// record starts the evidence of item. It is written in the test's last cleanup, after every
// cleanup registered later, so the leftovers an item failed to delete fail it too.
func record(t *testing.T, item string) *recorder {
	t.Helper()
	if !itemName.MatchString(item) {
		t.Fatalf("item %q is not a slug", item)
	}
	r := &recorder{t: t, ev: evidence{Item: item, Commit: commit, Cluster: cellInfo, StartedAt: time.Now().UTC(), Checks: []check{}, Artifacts: []string{}}}
	itemsMu.Lock()
	if _, dup := items[item]; dup {
		itemsMu.Unlock()
		t.Fatalf("item %s is recorded twice", item)
	}
	items[item] = r
	itemsMu.Unlock()
	t.Cleanup(r.write)
	return r
}

// check records one observation and fails the test when it does not hold. It returns passed.
func (r *recorder) check(name string, passed bool, observed any) bool {
	r.t.Helper()
	r.mu.Lock()
	r.ev.Checks = append(r.ev.Checks, check{Name: name, Passed: passed, Observed: observed})
	r.mu.Unlock()
	if !passed {
		raw, _ := json.Marshal(observed)
		r.t.Errorf("%s: %s does not hold; observed %s", r.ev.Item, name, raw)
	}
	return passed
}

// artifact keeps a raw file of the item under <item>/name.
func (r *recorder) artifact(name string, data []byte) {
	r.t.Helper()
	if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`).MatchString(name) {
		r.t.Fatalf("artifact %q is not a plain file name", name)
	}
	dir := filepath.Join(evidenceDir, r.ev.Item)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		r.t.Fatal(err)
	}
	r.mu.Lock()
	r.ev.Artifacts = append(r.ev.Artifacts, filepath.Join(r.ev.Item, name))
	r.mu.Unlock()
}

func (r *recorder) write() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ev.EndedAt = time.Now().UTC()
	r.ev.Passed = !r.t.Failed() && len(r.ev.Checks) > 0
	for _, c := range r.ev.Checks {
		r.ev.Passed = r.ev.Passed && c.Passed
	}
	if len(r.ev.Checks) == 0 {
		r.t.Errorf("%s recorded no check", r.ev.Item)
	}
	raw, err := json.MarshalIndent(r.ev, "", "  ")
	if err == nil {
		err = writeFile(filepath.Join(evidenceDir, r.ev.Item+".json"), raw)
	}
	if err != nil {
		r.t.Errorf("write the evidence of %s: %v", r.ev.Item, err)
		return
	}
	r.written = true
}

// writeSummary lists every item the run recorded and whether it passed. An item that wrote no
// evidence did not pass.
func writeSummary() error {
	itemsMu.Lock()
	defer itemsMu.Unlock()
	type entry struct {
		Item   string `json:"item"`
		Passed bool   `json:"passed"`
	}
	summary := struct {
		Commit  string      `json:"commit"`
		Cluster clusterInfo `json:"cluster"`
		Passed  bool        `json:"passed"`
		Items   []entry     `json:"items"`
	}{Commit: commit, Cluster: cellInfo, Passed: len(items) > 0, Items: []entry{}}
	for name, r := range items {
		passed := r.written && r.ev.Passed
		summary.Items = append(summary.Items, entry{Item: name, Passed: passed})
		summary.Passed = summary.Passed && passed
	}
	sort.Slice(summary.Items, func(i, j int) bool { return summary.Items[i].Item < summary.Items[j].Item })
	raw, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFile(filepath.Join(evidenceDir, "summary.json"), raw); err != nil {
		return err
	}
	if !summary.Passed {
		return errors.New("an item failed or wrote no evidence: see summary.json")
	}
	return nil
}

// writeFile replaces path whole, never leaving half a file.
func writeFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// namespace creates a namespace of the run on the cell, and deletes it when the test ends,
// waiting until the API server no longer has it.
func namespace(t *testing.T, prefix string) string {
	t.Helper()
	ctx := context.Background()
	name := prefix + "-" + runID
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{runLabel: runID}}}
	if _, err := cell.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil {
		t.Fatalf("namespace %s: %v", name, err)
	}
	t.Cleanup(func() {
		err := cell.CoreV1().Namespaces().Delete(ctx, name, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete namespace %s: %v", name, err)
			return
		}
		deadline := time.Now().Add(5 * time.Minute)
		for {
			_, err := cell.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("namespace %s is still there 5 minutes after its deletion (%v)", name, err)
				return
			}
			time.Sleep(2 * time.Second)
		}
	})
	return name
}
