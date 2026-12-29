// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// A job of CI keeps the downloads of its lock (INSTALL_TOOLS_DOWNLOADS, filled from
// actions/cache): with them a later run installs without the network, so an outage of a
// release host no longer fails it (#1883, yq on github.com answering 502 four times). What
// comes from that directory is checked against the lock like any download.
func TestInstallToolsInstallsFromItsDownloadsWithoutTheNetwork(t *testing.T) {
	tool := []byte("#!/bin/sh\necho kept\n")
	var served atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		_, _ = w.Write(tool)
	}))
	t.Cleanup(srv.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{"CURL_CA_BUNDLE=" + ca}
	downloads := filepath.Join(t.TempDir(), "downloads")
	env = append(env, "INSTALL_TOOLS_DOWNLOADS="+downloads)
	lock := "kept\t1.0.0\tlinux/amd64\t" + sha256Hex(tool) + "\t" + srv.URL + "/kept\t-\n"

	if _, out, err := installTools(t, lock, env, "linux/amd64"); err != nil {
		t.Fatalf("the first install: %v\n%s", err, out)
	}
	if served.Load() != 1 {
		t.Fatalf("the first install downloaded %d times, want once", served.Load())
	}
	if got, err := os.ReadFile(filepath.Join(downloads, sha256Hex(tool))); err != nil || string(got) != string(tool) {
		t.Fatalf("the downloads do not keep the checked file under its sha256: %q, %v", got, err)
	}
	srv.Close()
	dest, out, err := installTools(t, lock, env, "linux/amd64")
	if err != nil {
		t.Fatalf("the install from the downloads, with the host gone: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(filepath.Join(dest, "kept")); err != nil || string(got) != string(tool) {
		t.Fatalf("installed %q, %v; want the kept download", got, err)
	}
}

// A kept download that is not what the lock pins stops the install, as a download would.
func TestInstallToolsRefusesAKeptDownloadWithAnotherSha256(t *testing.T) {
	tool := []byte("#!/bin/sh\necho kept\n")
	downloads := t.TempDir()
	if err := os.WriteFile(filepath.Join(downloads, sha256Hex(tool)), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	lock := "kept\t1.0.0\tlinux/amd64\t" + sha256Hex(tool) + "\thttps://127.0.0.1:1/kept\t-\n"
	dest, out, err := installTools(t, lock, []string{"INSTALL_TOOLS_DOWNLOADS=" + downloads}, "linux/amd64")
	if err == nil {
		t.Fatalf("install-tools.sh installed a kept download with another sha256:\n%s", out)
	}
	if !strings.Contains(out, "kept 1.0.0") || !strings.Contains(out, "sha256") || !strings.Contains(out, downloads) {
		t.Errorf("the failure must name the tool, its version, the hash and the kept file, got:\n%s", out)
	}
	if entries, _ := os.ReadDir(dest); len(entries) > 0 {
		t.Errorf("installed %d tools after a failed check", len(entries))
	}
}
