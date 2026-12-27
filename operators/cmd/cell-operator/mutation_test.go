// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

const (
	barrierChart         = "../../../charts/loop-runtime-admission-policies/templates/cell-barrier.yaml"
	barrierSchema        = "../../../charts/loop-runtime-admission-policies/values.schema.json"
	releaseOperatorChart = "../../../charts/loop-runtime-admission-policies/templates/cell-release-operator.yaml"
)

// Each part of the barrier server's serving, and each link of the chart from a registration
// to the server, broken, makes its own test fail (#1296).
func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
		{Name: "the route probe's requests are unbounded", Edits: []mutationtest.Edit{{File: "release_operator.go",
			From: "probeCfg.Timeout = cfg.requestTimeout", To: "probeCfg.Timeout = 0"}},
			CaughtBy: []string{"TestEachLeaderOfTheReleaseOperatorRaisesTheGeneration"}, Cause: "the route probe's requests are not bounded"},
		{Name: "the release operator proves no route", Edits: []mutationtest.Edit{{File: "release_operator.go",
			From: "Generation: generation, Routes: l.routes,", To: "Generation: generation,"}},
			CaughtBy: []string{"TestEachLeaderOfTheReleaseOperatorRaisesTheGeneration"}, Cause: "the release operator proves no route"},
		{Name: "a leader keeps the generation of the one before it", Edits: []mutationtest.Edit{{File: "release_operator.go",
			From: "\tgeneration, err := barrier.Generations{Client: l.client, Namespace: l.namespace}.Next(ctx)\n",
			To:   "\tgeneration, err := int64(1), error(nil)\n\t_ = barrier.Generations{}\n"}},
			CaughtBy: []string{"TestEachLeaderOfTheReleaseOperatorRaisesTheGeneration"}, Cause: "the second leader's generation is 1, want 2"},
		{Name: "the release operator runs without the barrier", Edits: []mutationtest.Edit{{File: releaseOperatorChart,
			From: "{{- if not .Values.cellBarrier.enabled }}", To: "{{- if false }}"}},
			CaughtBy: []string{"TestChartRunsTheReleaseOperatorBehindTheBarrier"}, Cause: "with the release operator and no barrier = <nil>, want it refused"},
		{Name: "the release operator opens records for a namespace the barrier exempts", Edits: []mutationtest.Edit{{File: releaseOperatorChart,
			From: "--startup-namespaces=cert-manager,cosign-system", To: "--startup-namespaces=cert-manager"}},
			CaughtBy: []string{"TestChartRunsTheReleaseOperatorBehindTheBarrier"}, Cause: "they must be the same list"},
		{Name: "the release operator runs as another identity", Edits: []mutationtest.Edit{{File: releaseOperatorChart,
			From: "{{- $sa := .Values.cellDelivery.operatorServiceAccount }}", To: "{{- $sa := .Values.cellDelivery.agentServiceAccount }}"}},
			CaughtBy: []string{"TestChartRunsTheReleaseOperatorBehindTheBarrier"}, Cause: "want loop-runtime-delivery-operator"},
		{Name: "the agent's claims name no encoding", Edits: []mutationtest.Edit{{File: "main.go",
			From: "\t\tSnapshotEncodings: []string{cellapi.SnapshotEncodingGzip},\n", To: "\n"}},
			CaughtBy: []string{"TestTheAgentsClaimsNameGzip"}, Cause: "want gzip"},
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
		{Name: "the server is told no startup namespace", Edits: []mutationtest.Edit{{File: barrierChart, From: "            - --startup-namespaces=cert-manager,cosign-system\n", To: "            - --startup-namespaces=\n"}},
			CaughtBy: []string{"TestChartRegistersWhatTheServerAnswers"}},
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
		{Name: "the barrier runs one pod", Edits: []mutationtest.Edit{{File: barrierChart, From: "  replicas: {{ $b.replicas }}", To: "  replicas: 1"}},
			CaughtBy: []string{"TestChartKeepsTheBarrierAvailable"}},
		{Name: "the budget keeps one pod", Edits: []mutationtest.Edit{{File: barrierChart, From: "  minAvailable: {{ $b.minAvailable }}", To: "  minAvailable: 1"}},
			CaughtBy: []string{"TestChartKeepsTheBarrierAvailable"}},
		{Name: "the budget selects no barrier pod", Edits: []mutationtest.Edit{{File: barrierChart,
			From: "  minAvailable: {{ $b.minAvailable }}\n  selector:\n    matchLabels:\n      app.kubernetes.io/name: loop-runtime-barrier\n",
			To:   "  minAvailable: {{ $b.minAvailable }}\n  selector:\n    matchLabels:\n      app.kubernetes.io/name: loop-runtime-barrier-budget\n"}},
			CaughtBy: []string{"TestChartKeepsTheBarrierAvailable"}},
		{Name: "a rollout takes a pod away first", Edits: []mutationtest.Edit{{File: barrierChart, From: "      maxUnavailable: 0\n", To: "      maxUnavailable: 1\n"}},
			CaughtBy: []string{"TestChartKeepsTheBarrierAvailable"}},
		{Name: "two pods may share a node", Edits: []mutationtest.Edit{{File: barrierChart,
			From: "          topologyKey: kubernetes.io/hostname\n          whenUnsatisfiable: DoNotSchedule", To: "          topologyKey: kubernetes.io/hostname\n          whenUnsatisfiable: ScheduleAnyway"}},
			CaughtBy: []string{"TestChartKeepsTheBarrierAvailable"}},
		{Name: "the per node spread counts other pods", Edits: []mutationtest.Edit{{File: barrierChart,
			From: "          nodeTaintsPolicy: Honor\n          labelSelector:\n            matchLabels:\n              app.kubernetes.io/name: loop-runtime-barrier\n",
			To:   "          nodeTaintsPolicy: Honor\n          labelSelector:\n            matchLabels:\n              app.kubernetes.io/name: loop-runtime-other\n"}},
			CaughtBy: []string{"TestChartKeepsTheBarrierAvailable"}},
		{Name: "the pods take the platform's priority", Edits: []mutationtest.Edit{{File: barrierChart,
			From: "      priorityClassName: {{ $b.priorityClassName | quote }}", To: "      priorityClassName: {{ $.Values.priorityClassName | quote }}"}},
			CaughtBy: []string{"TestChartKeepsTheBarrierAvailable"}},
		{Name: "the schema takes any priority class", Edits: []mutationtest.Edit{{File: barrierSchema,
			From: "          \"enum\": [\n            \"system-cluster-critical\",\n            \"system-node-critical\"\n          ],\n", To: ""}},
			CaughtBy: []string{"TestChartRefusesABarrierItCannotRun"}},
		{Name: "the chart takes a budget above the replicas", Edits: []mutationtest.Edit{{File: barrierChart,
			From: "{{- if gt (int $b.minAvailable) (int $b.replicas) }}", To: "{{- if false }}"}},
			CaughtBy: []string{"TestChartRefusesABarrierItCannotRun"}},
		{Name: "the schema takes two replicas", Edits: []mutationtest.Edit{{File: barrierSchema,
			From: "          \"minimum\": 3,\n          \"description\": \"At least three", To: "          \"minimum\": 1,\n          \"description\": \"At least three"}},
			CaughtBy: []string{"TestChartRefusesABarrierItCannotRun"}},
	})
}
