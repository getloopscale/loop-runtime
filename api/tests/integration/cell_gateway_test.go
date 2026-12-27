// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/cellgateway"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/pkg/cellapi/cellapitest"
)

// The cell gateway as the API starts it, on the worker pool, over real mutual TLS and the
// delivery outbox in PostgreSQL: each cell's certificate reaches that cell's commands and
// no other's.
func TestCellGatewayHandsEachCellOnlyItsOwnCommands(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	const retired = "cell-gateway-retired"
	if _, err := f.admin.Exec(context.Background(), `INSERT INTO cells (cell_id, display_name, status) VALUES ($1, 'retired', 'retired')
		ON CONFLICT (cell_id) DO UPDATE SET status = 'retired'`, retired); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := f.admin.Exec(context.Background(), `DELETE FROM cells WHERE cell_id = $1`, retired); err != nil {
			t.Error(err)
		}
	})
	env0 := f.environment(t, doutTenant, "gateway-0", "cell-0")
	env1 := f.environment(t, doutTenant, "gateway-1", "cell-1")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env0, uuid.NewString(), "a"))
	f.record(t, doutTenant, deliveryRequest(doutTenant, env1, uuid.NewString(), "b"))

	gw := startCellGatewayOn(t, f, "cell-0", "cell-1", retired, "cell-not-registered")
	// claimAs runs in goroutines too: it reports a failure as a status of 0.
	claimAs := func(cellID string) (int, []string) {
		resp, err := gw.client(cellID).Post(gw.url+"/v1/cell/commands/claim", "application/json", strings.NewReader(`{"batch":8}`))
		if err != nil {
			t.Errorf("claim as %s: %v", cellID, err)
			return 0, nil
		}
		defer resp.Body.Close()
		var body struct {
			Commands []struct {
				EnvironmentUID string `json:"environment_uid"`
				ClaimID        string `json:"claim_id"`
				Snapshot       []byte `json:"snapshot"`
			} `json:"commands"`
		}
		if resp.StatusCode != http.StatusOK {
			return resp.StatusCode, nil
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Errorf("claim as %s: %v", cellID, err)
			return 0, nil
		}
		var envs []string
		for _, c := range body.Commands {
			if c.ClaimID == "" || string(c.Snapshot) == "" {
				t.Errorf("claimed command without its claim or snapshot: %+v", c)
				return 0, nil
			}
			envs = append(envs, c.EnvironmentUID)
		}
		return resp.StatusCode, envs
	}
	// Both cells claim at once: a transaction holds the commands table, both claims wait
	// behind it in the database, and it lets them through together.
	hold, holder := f.beginAdmin(t)
	if _, err := hold.Exec(context.Background(), `LOCK TABLE delivery_commands IN EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	type claimed struct {
		status int
		envs   []string
	}
	results := map[string]chan claimed{"cell-0": make(chan claimed, 1), "cell-1": make(chan claimed, 1)}
	for cellID, out := range results {
		go func() {
			status, envs := claimAs(cellID)
			out <- claimed{status, envs}
		}()
	}
	waitBlockedCountBehind(t, f.admin, holder, 2)
	if err := hold.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	for cellID, want := range map[string]string{"cell-0": env0.UID, "cell-1": env1.UID} {
		if got := <-results[cellID]; got.status != http.StatusOK || len(got.envs) != 1 || got.envs[0] != want {
			t.Fatalf("%s claimed %d %v, want only %s", cellID, got.status, got.envs, want)
		}
	}
	if status, envs := claimAs("cell-0"); status != http.StatusOK || len(envs) != 0 {
		t.Fatalf("cell-0 claimed again %d %v, want nothing while its claim holds", status, envs)
	}
	for _, cellID := range []string{retired, "cell-not-registered"} {
		if status, _ := claimAs(cellID); status != http.StatusForbidden {
			t.Fatalf("%s: status %d, want 403", cellID, status)
		}
	}
	gw.stop(t)
}

// cellGatewayOn is a cell gateway started as the API starts it, on the worker pool of an
// outbox fixture, with a certificate for each of its cells.
type cellGatewayOn struct {
	url         string
	roots       *x509.CertPool
	serverCAPEM []byte
	cellCA      *cellapitest.CA
	certs       map[string]tls.Certificate
	cancel      context.CancelFunc
	stopped     <-chan error
}

func startCellGatewayOn(t *testing.T, f deliveryOutboxFixture, cells ...string) *cellGatewayOn {
	t.Helper()
	return startCellGatewayOnWorker(t, f.worker, cells...)
}

// startCellGatewayOnWorker starts the gateway on the worker pool, as the API does.
func startCellGatewayOnWorker(t *testing.T, workerPool *pgxpool.Pool, cells ...string) *cellGatewayOn {
	t.Helper()
	serverCA, cellCA := cellapitest.NewCA(t, "server"), cellapitest.NewCA(t, "cells")
	_, certPEM, keyPEM := serverCA.Issue(t, cellapitest.ServerLeaf())
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	worker := &db.PgxAdapter{Pool: workerPool}
	addr, stopped, err := cellgateway.Start(ctx, "127.0.0.1:0", &cellgateway.FileCredentials{
		CertFile:     cellapitest.WriteFile(t, dir, "tls.crt", certPEM),
		KeyFile:      cellapitest.WriteFile(t, dir, "tls.key", keyPEM),
		ClientCAFile: cellapitest.WriteFile(t, dir, "ca.crt", cellCA.PEM),
	}, cellgateway.Config{
		TrustDomain: "cells.test", MaxConnectionAge: time.Minute, Registry: &store.PostgresCellRegistry{DB: worker},
		Outbox: &store.PostgresDeliveryOutbox{DB: worker}, Runs: &store.PostgresWorkflowRuns{DB: worker},
		Lease: doutLease, MaxBatch: 8,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	gw := &cellGatewayOn{
		url: "https://" + addr.String(), roots: x509.NewCertPool(), serverCAPEM: serverCA.PEM, cellCA: cellCA,
		certs: map[string]tls.Certificate{}, cancel: cancel, stopped: stopped,
	}
	gw.roots.AddCert(serverCA.Cert)
	for _, cellID := range cells {
		gw.certs[cellID], _, _ = cellCA.Issue(t, cellapitest.CellLeaf("cells.test", cellID))
	}
	return gw
}

// client presents the cell's certificate; it is safe to call from any goroutine.
func (gw *cellGatewayOn) client(cellID string) *http.Client {
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: gw.roots, Certificates: []tls.Certificate{gw.certs[cellID]}, MinVersion: tls.VersionTLS13,
	}}}
}

// post sends body as the cell and decodes the answer into out.
func (gw *cellGatewayOn) post(t *testing.T, cellID, path string, body, out any) int {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := gw.client(cellID).Post(gw.url+path, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("%s %s: %v", cellID, path, err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatalf("%s %s: answer %d: %v", cellID, path, resp.StatusCode, err)
	}
	return resp.StatusCode
}

func (gw *cellGatewayOn) stop(t *testing.T) {
	t.Helper()
	gw.cancel()
	if err, ok := <-gw.stopped; ok {
		t.Fatalf("the gateway stopped with %v, want a clean shutdown", err)
	}
}

// waitBlockedCountBehind returns once n backends wait for holder's locks.
func waitBlockedCountBehind(t *testing.T, pool *pgxpool.Pool, holder int32, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		var got int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid))`, holder).Scan(&got); err != nil {
			t.Fatalf("pg_blocking_pids behind %d: %v", holder, err)
		}
		if got >= n {
			return
		}
	}
}
