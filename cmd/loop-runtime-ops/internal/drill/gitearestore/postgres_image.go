// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package gitearestore

// PostgresImageDefault runs pg_dump and the scratch database: the newest minor of the major
// Gitea's database runs, pinned by digest so each run says what it ran. The database's minor
// moves on its own (RDS upgrades minors), so infra/tools/drill-postgres-pin.sh moves this pin to
// the newest published minor, by a pull request from .github/workflows/drill-postgres-pin.yml,
// and checkDumpable refuses a pg_dump that fell behind the server anyway.
const PostgresImageDefault = "postgres:16.16-alpine@sha256:32d89e53fae4fdd5b1dfc4d5b3bab30ddc63bc11828467ac89f80e4fcb9ae585"
