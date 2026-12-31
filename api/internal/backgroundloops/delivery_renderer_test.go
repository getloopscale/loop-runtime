// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package backgroundloops

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/release"
	"github.com/getloopscale/loop-runtime/api/internal/scaling"
	"github.com/getloopscale/loop-runtime/api/internal/wiringtest"
)

// A request role's outbox admits the operations only a render can start (a change of
// configuration, a deploy with no snapshot) because the decision worker renders them: the
// worker carries the operator's render with every dependency, on the worker pool.
func TestTheDecisionWorkerRendersWithTheOperatorsRender(t *testing.T) {
	worker := &db.PgxAdapter{}
	d := Deps{WorkerPool: worker, ReleaseStore: store.NewReleaseStoreSqlc(worker), BuildStore: store.NewBuildStoreSqlc(worker)}

	cfg := config.Config{
		RegistryURL: "registry.test", BaseDomain: "example.test", ClusterIssuer: "issuer", CustomDomainTLS: "edge",
		PrometheusAddress: "http://prometheus.test", ProgressiveDelivery: true, LeanResources: true, CanaryPausePercent: 50,
	}
	w := newDecisionWorker(cfg, d, &store.PostgresDeliveryActivationEffects{DB: worker},
		slog.New(slog.NewTextHandler(io.Discard, nil)))

	render, ok := w.Renderer.(*release.OperatorRender)
	if !ok {
		t.Fatalf("decision worker renderer = %T, want *release.OperatorRender", w.Renderer)
	}
	inputs, ok := render.Inputs.(*scaling.ReleaseScaler)
	if render.Releases == nil || render.Pause == nil || !ok || inputs.Releases == nil || inputs.Builds == nil ||
		inputs.Configs == nil || inputs.Plans == nil {
		t.Fatalf("render = %+v (inputs %+v), want releases, a release scaler with releases, builds, configs and plans, and the pause", render, inputs)
	}
	wiringtest.RequireScalarsSet(t, inputs.Render, nil)
	if render.Reader != worker {
		t.Fatalf("the render reads the pause on %v, want the worker pool", render.Reader)
	}
	if outbox := RequestOutbox(worker); !outbox.RendersStartingOperations || outbox.DB != worker {
		t.Fatalf("RequestOutbox = %+v, want an outbox on the pool that leaves rendering to the worker", outbox)
	}
}

// Only RequestOutbox sets RendersStartingOperations outside tests, so no request role admits
// an operation a decision worker without the render would fail.
func TestOnlyTheRequestOutboxLeavesRenderingToTheWorker(t *testing.T) {
	root := filepath.Join("..", "..")
	var setters []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if kv, ok := n.(*ast.KeyValueExpr); ok {
				if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "RendersStartingOperations" {
					setters = append(setters, path)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "internal", "backgroundloops", "loops.go")
	if len(setters) != 1 || setters[0] != want {
		t.Fatalf("RendersStartingOperations is set in %v, want only RequestOutbox in %s", setters, want)
	}
}
