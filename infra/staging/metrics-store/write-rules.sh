#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# write-rules.sh <dir>: writes into <dir> every rule file staging's metrics store loads: the
# ones render_rules.py renders and the store's own (rules/). install.sh and push-rules.sh
# both send what it writes.
set -euo pipefail

out="${1:?usage: write-rules.sh <dir>}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
python3 -I "$HERE/render_rules.py" "$out"
cp "$HERE"/rules/*.yml "$out/"
