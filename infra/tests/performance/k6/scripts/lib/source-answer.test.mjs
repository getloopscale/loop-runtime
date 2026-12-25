// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Behaviour of source-answer.js, run by infra/tests/unit/k6_source_answer_test.go.
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { pinnedSourceID } from './source-answer.js'

const digest = 'ab'.repeat(32)
const valid = { commit_sha: `ch-${digest}`, source_digest: digest, source_size: 42, apps: ['app'] }

test('an answer that pins the stored archive gives its source id', () => {
  assert.equal(pinnedSourceID(valid), `ch-${digest}`)
})

for (const [name, answer] of Object.entries({
  'no answer': null,
  'a commit_sha alone': { commit_sha: 'src-1' },
  'a reference of another digest': { ...valid, commit_sha: `ch-${'cd'.repeat(32)}` },
  'a digest that is not 64 hex': { ...valid, source_digest: 'xyz', commit_sha: 'ch-xyz' },
  'no size': { commit_sha: valid.commit_sha, source_digest: digest, apps: ['app'] },
  'a size of zero': { ...valid, source_size: 0 },
  'a fractional size': { ...valid, source_size: 1.5 },
  'no apps': { commit_sha: valid.commit_sha, source_digest: digest, source_size: 42 },
  'an app that is null': { ...valid, apps: [null] },
  'an app that is an object': { ...valid, apps: [{ name: 'app' }] },
  'a digest that is a list': { ...valid, source_digest: [digest] },
})) {
  test(`an answer with ${name} gives no source id`, () => {
    assert.equal(pinnedSourceID(answer), '')
  })
}
