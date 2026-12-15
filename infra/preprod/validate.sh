#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# validate.sh <sha>: validates the commit installed on preprod, from a machine inside its VPC
# (infra/validate/environments/preprod.sh says what it needs). Exits 0 only when every journey and
# every screen passed, and leaves the evidence in $RUNNER_TEMP/validate-evidence.
#
# It stops at 100 minutes, so the job, which has 110, still has time to keep the evidence.
set -euo pipefail

exec timeout --kill-after=2m 100m bash "$(dirname "${BASH_SOURCE[0]}")/../validate/validate.sh" preprod "$@"
