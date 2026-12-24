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
		{Name: "the server is told no exempt namespace", Edits: []mutationtest.Edit{{File: barrierChart, From: "            - --exempt-namespaces=argo-rollouts,cert-manager,cosign-system,external-secrets,keda,loop-runtime-edge-canary,loop-runtime-sandbox,monitoring,traefik\n", To: "            - --exempt-namespaces=\n"}},
			CaughtBy: []string{"TestChartRegistersWhatTheServerAnswers"}},
		{Name: "two pods may share a node", Edits: []mutationtest.Edit{{File: barrierChart, From: "            - topologyKey: kubernetes.io/hostname\n              labelSelector:", To: "            - topologyKey: topology.kubernetes.io/zone\n              labelSelector:"}},
			CaughtBy: []string{"TestChartKeepsTheBarrierUpThroughANodesLoss"}},
		{Name: "a rollout surges a pod", Edits: []mutationtest.Edit{{File: barrierChart, From: "      maxUnavailable: 1\n      maxSurge: 0", To: "      maxUnavailable: 0\n      maxSurge: 1"}},
			CaughtBy: []string{"TestChartKeepsTheBarrierUpThroughANodesLoss"}},
		{Name: "a rollout surges a share of the pods", Edits: []mutationtest.Edit{{File: barrierChart, From: "      maxUnavailable: 1\n      maxSurge: 0", To: "      maxUnavailable: 1\n      maxSurge: \"25%\""}},
			CaughtBy: []string{"TestChartKeepsTheBarrierUpThroughANodesLoss"}},
		{Name: "the anti-affinity looks at another namespace", Edits: []mutationtest.Edit{{File: barrierChart, From: "            - topologyKey: kubernetes.io/hostname\n", To: "            - topologyKey: kubernetes.io/hostname\n              namespaces: [another-namespace]\n"}},
			CaughtBy: []string{"TestChartKeepsTheBarrierUpThroughANodesLoss"}},
		{Name: "a budget of every pod is accepted", Edits: []mutationtest.Edit{{File: barrierChart, From: "{{- if ge (int $b.minAvailable) (int $b.replicas) }}", To: "{{- if gt (int $b.minAvailable) (int $b.replicas) }}"}},
			CaughtBy: []string{"TestChartRefusesABarrierItCannotRun"}},
		{Name: "no policy lets the API server in", Edits: []mutationtest.Edit{{File: barrierChart, From: "        - port: webhook\n          protocol: TCP\n        - port: health", To: "        - port: health"}},
			CaughtBy: []string{"TestChartRegistersWhatTheServerAnswers"}},
		{Name: "a terminating pod stops serving at once", Edits: []mutationtest.Edit{{File: barrierChart, From: "          lifecycle:\n            preStop:\n              sleep:\n                seconds: 15\n", To: ""}},
			CaughtBy: []string{"TestChartRegistersWhatTheServerAnswers"}},
		{Name: "the Service selects no pod", Edits: []mutationtest.Edit{{File: barrierChart, From: "spec:\n  selector:\n    app.kubernetes.io/name: loop-runtime-barrier\n    app.kubernetes.io/instance: {{ .Release.Name | quote }}\n  ports:", To: "spec:\n  ports:"}},
			CaughtBy: []string{"TestChartRegistersWhatTheServerAnswers"}},
		{Name: "the server listens on loopback", Edits: []mutationtest.Edit{{File: barrierChart, From: "--webhook-bind-address=:9443", To: "--webhook-bind-address=127.0.0.1:9443"}},
			CaughtBy: []string{"TestChartRegistersWhatTheServerAnswers"}},
		{Name: "the serving key pair has no issuer", Edits: []mutationtest.Edit{{File: barrierChart, From: "    kind: Issuer\n    name: loop-runtime-barrier-ca\n", To: "    kind: Issuer\n    name: loop-runtime-barrier-missing\n"}},
			CaughtBy: []string{"TestChartRegistersWhatTheServerAnswers"}},
		{Name: "the key is mounted under another name", Edits: []mutationtest.Edit{{File: barrierChart, From: "              - key: tls.key\n                path: tls.key", To: "              - key: tls.key\n                path: wrong.key"}},
			CaughtBy: []string{"TestChartRegistersWhatTheServerAnswers"}},
		{Name: "the delivery writers are left out of the exclusion", Edits: []mutationtest.Edit{{File: barrierChart, From: "{{- $exclusionSystem := concat $b.exclusionSystem (list", To: "{{- $exclusionSystem := $b.exclusionSystem }}{{- $_ := (list"}},
			CaughtBy: []string{"TestChartLetsTheCellsWritersCreate"}},
		{Name: "the registry token minter is left out of the exclusion", Edits: []mutationtest.Edit{{File: barrierChart, From: "{{- $exclusionSystem = append $exclusionSystem", To: "{{- $_ := append $exclusionSystem"}},
			CaughtBy: []string{"TestChartLetsTheCellsWritersCreate"}},
		{Name: "the key is not mounted", Edits: []mutationtest.Edit{{File: barrierChart, From: "              - key: tls.key\n                path: tls.key\n", To: ""}},
			CaughtBy: []string{"TestChartRegistersWhatTheServerAnswers"}},
		{Name: "the policy lets in UDP only", Edits: []mutationtest.Edit{{File: barrierChart, From: "        - port: webhook\n          protocol: TCP", To: "        - port: webhook\n          protocol: UDP"}},
			CaughtBy: []string{"TestChartRegistersWhatTheServerAnswers"}},
	})
}
