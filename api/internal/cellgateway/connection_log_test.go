// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway_test

import (
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/cellapi/cellapitest"
)

// connectedLines are the gateway's "cell connected" log records, decoded.
func connectedLines(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if rec["msg"] == "cell gateway: cell connected" {
			out = append(out, rec)
		}
	}
	return out
}

// Each connection a cell opens is logged once, with the cell and the serial of the
// certificate it authenticated with, so a rotation shows as a new serial on the next
// connection. The record names nothing else of the certificate.
func TestGatewayLogsTheCellAndCertificateSerialOncePerConnection(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	first, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	c := g.client(&first)
	for range 3 {
		if status, body, err := g.claim(t, c, `{"batch":1,"protocol_version":2}`); err != nil || status != http.StatusOK {
			t.Fatalf("claim: %d %s %v", status, body, err)
		}
	}
	serial := func(cert []byte) string {
		leaf, err := x509.ParseCertificate(cert)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%X", leaf.SerialNumber)
	}
	lines := connectedLines(t, g.logs.String())
	if len(lines) != 1 {
		t.Fatalf("three requests on one connection logged %d connections, want 1: %s", len(lines), g.logs.String())
	}
	keys := make([]string, 0, len(lines[0]))
	for k := range lines[0] {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"cell_id", "cert_serial", "level", "msg", "time"}; !slices.Equal(keys, want) {
		t.Errorf("the record has %v, want only %v", keys, want)
	}
	if lines[0]["cell_id"] != "cell-0" || lines[0]["cert_serial"] != serial(first.Certificate[0]) {
		t.Errorf("record %v, want cell-0 and serial %s", lines[0], serial(first.Certificate[0]))
	}

	// The rotated certificate, on the connection the next handshake opens.
	rotated, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	if status, body, err := g.claim(t, g.client(&rotated), `{"batch":1,"protocol_version":2}`); err != nil || status != http.StatusOK {
		t.Fatalf("claim with the rotated certificate: %d %s %v", status, body, err)
	}
	lines = connectedLines(t, g.logs.String())
	if len(lines) != 2 || lines[1]["cert_serial"] != serial(rotated.Certificate[0]) {
		t.Fatalf("after the rotation: %v, want a second record with serial %s", lines, serial(rotated.Certificate[0]))
	}
	if strings.Contains(g.logs.String(), "BEGIN CERTIFICATE") {
		t.Error("the log holds a certificate")
	}
}

// A request that does not authenticate logs no connection.
func TestGatewayLogsNoConnectionForARefusedCell(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	unknown, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-9"))
	if status, _, err := g.claim(t, g.client(&unknown), `{"batch":1,"protocol_version":2}`); err != nil || status != http.StatusForbidden {
		t.Fatalf("claim of an unregistered cell: %d %v, want 403", status, err)
	}
	if lines := connectedLines(t, g.logs.String()); len(lines) != 0 {
		t.Errorf("a refused cell was logged as connected: %v", lines)
	}
}
