// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package shellscript is the one vocabulary the shell-script gates share for
// classifying a script: which CLIs make a script effectful and the disposition
// codes a script can be proposed for.
package shellscript

import (
	"regexp"
)

// EffectfulCLI matches an invocation of a CLI that acts on live infrastructure.
// A script that runs one is not pure logic: porting it to Go would only wrap the
// same call (a forbidden shell-wrap).
var EffectfulCLI = regexp.MustCompile(`\b(kubectl|k3d|helm|helmfile|cosign|argocd|doctl|pulumi|terraform)\b`)

// Disposition is a proposed fate for a shell script.
type Disposition string

// The disposition vocabulary, one name per outcome.
const (
	KeepOperator               Disposition = "KEEP-OPERATOR"
	KeepOrchestrator           Disposition = "KEEP-ORCHESTRATOR"
	DelegateHelmfile           Disposition = "DELEGATE-HELMFILE"
	DelegateArgoCD             Disposition = "DELEGATE-ARGOCD"
	MigrateGoPureFn            Disposition = "MIGRATE-GO-PUREFN"
	MigrateGoSDK               Disposition = "MIGRATE-GO-SDK"
	MigrateGinkgo              Disposition = "MIGRATE-GINKGO"
	MigrateGenerator           Disposition = "MIGRATE-GENERATOR"
	MigrateLoopRuntimeOpsDrill Disposition = "MIGRATE-LOOP_RUNTIME-OPS-DRILL"
	AutoDie                    Disposition = "AUTO-DIE"
	DeleteDead                 Disposition = "DELETE-DEAD"
	ReviewNeeded               Disposition = "REVIEW-NEEDED"
)
