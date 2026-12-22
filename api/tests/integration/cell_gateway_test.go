// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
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

	"github.com/getloopscale/loop-runtime/api/internal/cellgateway"
	"github.com/getloopscale/loop-runtime/api/internal/cellgateway/cellgatewaytest"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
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

	serverCA, cellCA := cellgatewaytest.NewCA(t, "server"), cellgatewaytest.NewCA(t, "cells")
	_, certPEM, keyPEM := serverCA.Issue(t, cellgatewaytest.ServerLeaf())
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	worker := &db.PgxAdapter{Pool: f.worker}
	addr, stopped, err := cellgateway.Start(ctx, "127.0.0.1:0", &cellgateway.FileCredentials{
		CertFile:     cellgatewaytest.WriteFile(t, dir, "tls.crt", certPEM),
		KeyFile:      cellgatewaytest.WriteFile(t, dir, "tls.key", keyPEM),
		ClientCAFile: cellgatewaytest.WriteFile(t, dir, "ca.crt", cellCA.PEM),
	}, cellgateway.Config{
		TrustDomain: "cells.test", Registry: &store.PostgresCellRegistry{DB: worker},
		Outbox: &store.PostgresDeliveryOutbox{DB: worker}, Lease: doutLease, MaxBatch: 8,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(serverCA.Cert)
	claimAs := func(cellID string) (int, []string) {
		t.Helper()
		cert, _, _ := cellCA.Issue(t, cellgatewaytest.CellLeaf("cells.test", cellID))
		c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs: roots, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13,
		}}}
		resp, err := c.Post("https://"+addr.String()+"/v1/cell/commands/claim", "application/json", strings.NewReader(`{"batch":8}`))
		if err != nil {
			t.Fatalf("claim as %s: %v", cellID, err)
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
			t.Fatal(err)
		}
		var envs []string
		for _, c := range body.Commands {
			if c.ClaimID == "" || string(c.Snapshot) == "" {
				t.Fatalf("claimed command without its claim or snapshot: %+v", c)
			}
			envs = append(envs, c.EnvironmentUID)
		}
		return resp.StatusCode, envs
	}
	if status, envs := claimAs("cell-0"); status != http.StatusOK || len(envs) != 1 || envs[0] != env0.UID {
		t.Fatalf("cell-0 claimed %d %v, want only %s", status, envs, env0.UID)
	}
	if status, envs := claimAs("cell-1"); status != http.StatusOK || len(envs) != 1 || envs[0] != env1.UID {
		t.Fatalf("cell-1 claimed %d %v, want only %s", status, envs, env1.UID)
	}
	if status, envs := claimAs("cell-0"); status != http.StatusOK || len(envs) != 0 {
		t.Fatalf("cell-0 claimed again %d %v, want nothing while its claim holds", status, envs)
	}
	for _, cellID := range []string{retired, "cell-not-registered"} {
		if status, _ := claimAs(cellID); status != http.StatusForbidden {
			t.Fatalf("%s: status %d, want 403", cellID, status)
		}
	}
	cancel()
	if err, ok := <-stopped; ok {
		t.Fatalf("the gateway stopped with %v, want a clean shutdown", err)
	}
}
