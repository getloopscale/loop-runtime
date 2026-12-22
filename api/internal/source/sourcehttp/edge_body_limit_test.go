// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcehttp

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// The edge (Traefik's body-limit middleware, which the API route attaches)
// buffers the whole request and answers 413 past its bound, before the handler
// runs. The bound must be the handler's: an archive at the largest size the API
// accepts arrives inside a multipart envelope, so an edge sized to the archive
// alone refuses it with a 413 the API never sees.
func TestTheEdgeAdmitsTheLargestUploadTheHandlerAccepts(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "infra", "helm", "traefik", "middlewares.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var limit int64 = -1
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var doc struct {
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
			Spec struct {
				Buffering struct {
					MaxRequestBodyBytes int64 `yaml:"maxRequestBodyBytes"`
				} `yaml:"buffering"`
			} `yaml:"spec"`
		}
		if err := dec.Decode(&doc); err != nil {
			break
		}
		if doc.Metadata.Name == "body-limit" {
			limit = doc.Spec.Buffering.MaxRequestBodyBytes
		}
	}
	if limit != maxUploadBodySize {
		t.Fatalf("the edge admits %d bytes, the handler %d: they must be the same bound", limit, maxUploadBodySize)
	}
}
