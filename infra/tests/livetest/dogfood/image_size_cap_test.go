// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func bundleFiles(t *testing.T, bundle []byte) map[string][]byte {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(bundle))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		files[h.Name] = data
	}
}

// The bundle with a build script keeps every file of the probe app and adds the script to
// its package.json, next to start.
func TestProbeAppBundleWithBuildAddsTheScript(t *testing.T) {
	plain, err := ProbeAppBundle("image-cap")
	if err != nil {
		t.Fatal(err)
	}
	withBuild, err := ProbeAppBundleWithBuild("image-cap", "head -c 10 /dev/urandom > ballast.bin")
	if err != nil {
		t.Fatal(err)
	}
	want, got := bundleFiles(t, plain), bundleFiles(t, withBuild)
	if len(got) != len(want) {
		t.Fatalf("bundle files = %d, want %d", len(got), len(want))
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(got["package.json"], &pkg); err != nil {
		t.Fatal(err)
	}
	if pkg.Scripts["build"] != "head -c 10 /dev/urandom > ballast.bin" || pkg.Scripts["start"] != "node server.js" {
		t.Errorf("scripts = %v", pkg.Scripts)
	}
	if !bytes.Equal(got["server.js"], want["server.js"]) || !bytes.Equal(got[".loopzero/services.json"], want[".loopzero/services.json"]) {
		t.Error("the bundle changed a file other than package.json")
	}
}

// Kratos answers 204 to a deleted identity and 404 to one already gone; both are done.
// Anything else is an error.
func TestDeleteIdentityAcceptsDeletedAndGone(t *testing.T) {
	for status, wantErr := range map[int]bool{http.StatusNoContent: false, http.StatusNotFound: false, http.StatusInternalServerError: true} {
		var path, method string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path, method = r.URL.Path, r.Method
			w.WriteHeader(status)
		}))
		err := DeleteIdentity(context.Background(), server.Client(), server.URL, "id-1")
		server.Close()
		if (err != nil) != wantErr {
			t.Errorf("HTTP %d: err = %v, want error %v", status, err, wantErr)
		}
		if method != http.MethodDelete || path != "/admin/identities/id-1" {
			t.Errorf("request = %s %s", method, path)
		}
	}
}
