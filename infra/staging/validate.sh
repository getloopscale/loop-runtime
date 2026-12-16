#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# validate.sh <sha>: validates a commit deployed to staging. infra/staging/deploy.sh runs it.
exec bash "$(dirname "${BASH_SOURCE[0]}")/../validate/validate.sh" staging "$@"
