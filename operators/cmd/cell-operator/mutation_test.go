// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

const barrierChart = "../../../charts/loop-runtime-admission-policies/templates/cell-barrier.yaml"

// Each part of the barrier server's serving, and each link of the chart from a registration
// to the server, broken, makes its own test fail (#1296).
func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
		{Name: "the server closes the requests in flight when it stops", Edits: []mutationtest.Edit{{File: "barrier_server.go",
			From: "if err := s.Shutdown(shutdown); err != nil && stop == nil {", To: "if err := s.Close(); err != nil && stop == nil && shutdown != nil {"}},
			CaughtBy: []string{"TestBarrierServerAnswersTheReviewInFlightWhenItStops"}},
		{Name: "the server keeps the key pair it started with", Edits: []mutationtest.Edit{{File: "barrier_server.go",
			From: "GetCertificate: watcher.GetCertificate,", To: "GetCertificate: firstCertificate(watcher),"}, {File: "barrier_server.go",
			From: "// runBarrierServer serves", To: "func firstCertificate(w *certwatcher.CertWatcher) func(*tls.ClientHelloInfo) (*tls.Certificate, error) {\n\tc, err := w.GetCertificate(nil)\n\treturn func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return c, err }\n}\n\n// runBarrierServer serves"}},
			CaughtBy: []string{"TestBarrierServerServesARenewedKeyPair"}},
		{Name: "the server reports ready while it stops", Edits: []mutationtest.Edit{{File: "barrier_server.go",
			From: "\tready.Store(false)\n", To: "\n"}},
			CaughtBy: []string{"TestBarrierServerAnswersTheReviewInFlightWhenItStops"}},
		{Name: "the Service leads to the health port", Edits: []mutationtest.Edit{{File: barrierChart, From: "      targetPort: webhook", To: "      targetPort: health"}},
			CaughtBy: []string{"TestChartRegistersWhatTheServerAnswers"}},
		{Name: "the server listens on another port", Edits: []mutationtest.Edit{{File: barrierChart, From: "--webhook-bind-address=:9443", To: "--webhook-bind-address=:9444"}},
			CaughtBy: []string{"TestChartRegistersWhatTheServerAnswers"}},
		{Name: "the serving certificate is for another name", Edits: []mutationtest.Edit{{File: barrierChart, From: "    - loop-runtime-barrier.{{ $ns }}.svc", To: "    - barrier.{{ $ns }}.svc"}},
			CaughtBy: []string{"TestChartRegistersWhatTheServerAnswers"}},
		{Name: "the server reads the CA's key pair", Edits: []mutationtest.Edit{{File: barrierChart, From: "            secretName: loop-runtime-barrier-tls", To: "            secretName: loop-runtime-barrier-ca"}},
			CaughtBy: []string{"TestChartRegistersWhatTheServerAnswers"}},
		{Name: "the server is told no startup namespace", Edits: []mutationtest.Edit{{File: barrierChart, From: "            - --startup-namespaces=cert-manager\n", To: "            - --startup-namespaces=\n"}},
			CaughtBy: []string{"TestChartRegistersWhatTheServerAnswers"}},
	})
}
