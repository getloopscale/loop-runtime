// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

/**
 * The source id of an upload answer that describes the archive the API stored:
 * commit_sha is ch- and source_digest, the digest 64 lowercase hex, the size a
 * positive integer and the apps a list of names. '' for any other answer, so no build
 * names a source the answer does not pin.
 *
 * @param {any} body the decoded answer of POST /api/v1/source/upload
 * @returns {string}
 */
export function pinnedSourceID(body) {
  if (typeof body !== 'object' || body === null) return '';
  if (typeof body.source_digest !== 'string' || !/^[0-9a-f]{64}$/.test(body.source_digest)) return '';
  if (body.commit_sha !== `ch-${body.source_digest}`) return '';
  if (!Number.isSafeInteger(body.source_size) || body.source_size <= 0) return '';
  if (!Array.isArray(body.apps) || !body.apps.every((app) => typeof app === 'string')) return '';
  return body.commit_sha;
}
