#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# validate.sh <sha>: validates the commit installed on preprod, from a machine inside its VPC
# (infra/validate/environments/preprod.sh says what it needs). Exits 0 only when every journey and
# every screen passed, and leaves the evidence in $RUNNER_TEMP/validate-evidence.
#
# It stops at 150 minutes, and then has 3 to clean up and to keep in the evidence what had passed.
# The job that calls it and its credentials must last longer (getloopscale/infra-live,
# preprod-clusters.yml).
set -euo pipefail

exec timeout --kill-after=3m 150m bash "$(dirname "${BASH_SOURCE[0]}")/../validate/validate.sh" preprod "$@"
