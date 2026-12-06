#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# platform-issued-keys.sh <secret-id>
#
# Writes into the platform secret the keys a third party issues, from the JSON object the
# host keeps in PLATFORM_ISSUED_KEYS_FILE (mode 0600), for example
#   {"data-plane-openai-api-key": "..."}
#
# seed-aws-platform-secret.sh can only give such a key a placeholder, and a rebuild empties
# the emulator's Secrets Manager. Run after the seed, this puts the real values back. A key
# the file does not name keeps its value, and nothing is written when nothing changes.
#
# A host without the file is left alone. No value is ever printed; the script reports key
# names only.
set -euo pipefail

SECRET_ID="${1:?usage: $0 <secret-id>}"
FILE="${PLATFORM_ISSUED_KEYS_FILE:-/etc/loop-runtime-staging/platform-issued-keys.json}"

log() { printf '[platform-issued-keys] %s\n' "$*" >&2; }

if [[ ! -f "$FILE" ]]; then
  log "no $FILE; $SECRET_ID keeps the keys it has"
  exit 0
fi
command -v aws >/dev/null || { log "ERROR: aws CLI not on PATH"; exit 2; }
command -v python3 >/dev/null || { log "ERROR: python3 not on PATH"; exit 2; }

tmp="$(mktemp)"
trap 'rm -f "$tmp"' EXIT
chmod 600 "$tmp"

changed="$(aws secretsmanager get-secret-value --secret-id "$SECRET_ID" --query SecretString --output text |
  python3 -I -c '
import json, sys

path, out = sys.argv[1], sys.argv[2]
try:
    issued = json.load(open(path))
except ValueError as err:
    sys.exit(f"{path} is not JSON: {err.msg}")
if not isinstance(issued, dict):
    sys.exit(f"{path} must hold a JSON object of key names and values")
for key, value in issued.items():
    if not isinstance(value, str) or not value:
        sys.exit(f"{path}: the key {key} has no value")
try:
    doc = json.loads(sys.stdin.read())
except ValueError:
    doc = {}
if not isinstance(doc, dict):
    doc = {}
changed = [key for key, value in issued.items() if doc.get(key) != value]
doc.update(issued)
json.dump(doc, open(out, "w"))
print(" ".join(changed))
' "$FILE" "$tmp")" || { log "ERROR: $SECRET_ID was not changed"; exit 1; }

if [[ -z "$changed" ]]; then
  log "$SECRET_ID already holds the keys of $FILE"
  exit 0
fi
aws secretsmanager put-secret-value --secret-id "$SECRET_ID" --secret-string "file://$tmp" >/dev/null
log "$SECRET_ID: wrote $changed"
