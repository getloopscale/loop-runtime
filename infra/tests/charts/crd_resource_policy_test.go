// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/getloopscale/loop-runtime/infra/tests/helm/chartrender"
)

// crdCharts returns every chart of infra/helm and charts/ whose templates or files hold a
// CustomResourceDefinition, by its path relative to the repository.
func crdCharts(t *testing.T) []string {
	t.Helper()
	root := repoRoot(t)
	var found []string
	for _, pattern := range []string{"infra/helm/*/Chart.yaml", "charts/*/Chart.yaml"} {
		manifests, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			t.Fatal(err)
		}
		for _, manifest := range manifests {
			dir := filepath.Dir(manifest)
			holds := false
			for _, sub := range []string{"templates", "files"} {
				err := filepath.WalkDir(filepath.Join(dir, sub), func(path string, d fs.DirEntry, err error) error {
					if errors.Is(err, fs.ErrNotExist) {
						return filepath.SkipDir
					}
					if err != nil || d.IsDir() || holds {
						return err
					}
					raw, err := os.ReadFile(path)
					if err != nil {
						return err
					}
					holds = bytes.Contains(raw, []byte("kind: CustomResourceDefinition"))
					return nil
				})
				if err != nil {
					t.Fatalf("walk %s: %v", dir, err)
				}
			}
			if holds {
				rel, err := filepath.Rel(root, dir)
				if err != nil {
					t.Fatal(err)
				}
				found = append(found, rel)
			}
		}
	}
	return found
}

// Helm deletes a resource an upgrade no longer renders, even one another release has taken
// ownership of, unless the live object says helm.sh/resource-policy keep, and it deletes the
// release's resources on uninstall. A CRD that goes takes every object of its kind with it:
// moving the keda.sh CRDs to keda-crds deleted every ScaledObject until the CRDs said keep
// (Observado with helm v3.22.1 on kind). So every CRD a chart of ours renders says keep, and a
// new CRD chart is held to it without anyone remembering.
func TestEveryCRDOurChartsInstallSaysKeep(t *testing.T) {
	charts := crdCharts(t)
	for _, want := range []string{"infra/helm/keda-crds", "infra/helm/keda-http-addon-crds"} {
		if !slices.Contains(charts, want) {
			t.Fatalf("the CRD charts found are %v, without %s", charts, want)
		}
	}
	for _, chart := range charts {
		t.Run(chart, func(t *testing.T) {
			path := filepath.Join(repoRoot(t), chart)
			opts, err := chartrender.NewOptions(path, "")
			if err != nil {
				t.Fatal(err)
			}
			out, err := chartrender.RenderTemplateE(t, opts, path, "crd-policy", nil)
			if err != nil {
				t.Fatalf("render %s with its defaults: %v", chart, err)
			}
			decoder := yaml.NewDecoder(bytes.NewReader([]byte(out)))
			crds := 0
			for {
				var doc struct {
					Kind     string `yaml:"kind"`
					Metadata struct {
						Name        string            `yaml:"name"`
						Annotations map[string]string `yaml:"annotations"`
					} `yaml:"metadata"`
				}
				err := decoder.Decode(&doc)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("the render of %s is not YAML: %v", chart, err)
				}
				if doc.Kind != "CustomResourceDefinition" {
					continue
				}
				crds++
				if doc.Metadata.Annotations["helm.sh/resource-policy"] != "keep" {
					t.Errorf("%s renders the CRD %s without helm.sh/resource-policy keep", chart, doc.Metadata.Name)
				}
			}
			if crds == 0 {
				t.Errorf("%s holds a CustomResourceDefinition and renders none with its defaults", chart)
			}
		})
	}
}
