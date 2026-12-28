// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package gitearestore

// PostgresImageDefault runs pg_dump and the scratch database: the newest minor of the major
// Gitea's database runs, pinned by digest so each run says what it ran. The database's minor
// moves on its own (RDS upgrades minors), so infra/tools/drill-postgres-pin.sh moves this pin to
// the newest published minor, by a pull request from .github/workflows/drill-postgres-pin.yml,
// and checkDumpable refuses a pg_dump that fell behind the server anyway.
const PostgresImageDefault = "postgres:16.16-alpine@sha256:e7642ac3e515e24afb33f63eb6a21f3326e4c0ae6110129f5ef206ee48502c93"
