// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Behaviour of ensureProject (project.mjs), run by infra/tests/unit/staging_screens_test.go.
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { ensureProject } from './project.mjs'

// A stand-in for the console's /engine routes: answers from `routes` by "METHOD path" and
// records every call.
function fakeEngine(routes) {
  const calls = []
  const request = async (method, path, body) => {
    calls.push({ method, path, body })
    const answer = routes[`${method} ${path}`]
    if (!answer) throw new Error(`unexpected call ${method} ${path}`)
    return answer
  }
  return { calls, request }
}

test('a project that exists is left alone', async () => {
  const engine = fakeEngine({ 'GET /engine/api/v1/projects/staging-validate': { status: 200, text: '{}' } })
  assert.equal(await ensureProject(engine.request, 'staging-validate'), 'exists')
  assert.deepEqual(engine.calls.map((c) => c.method), ['GET'])
})

// #426: app-lifecycle step 8 deletes the project, and when no journey recreates it after,
// the Project overview screen got 404s.
test('a project a journey deleted is created again', async () => {
  const engine = fakeEngine({
    'GET /engine/api/v1/projects/staging-validate': { status: 404, text: '{"error":"not found"}' },
    'POST /engine/api/v1/projects': { status: 201, text: '{"name":"staging-validate"}' },
  })
  assert.equal(await ensureProject(engine.request, 'staging-validate'), 'created')
  assert.deepEqual(engine.calls[1], { method: 'POST', path: '/engine/api/v1/projects', body: { name: 'staging-validate' } })
})

test('a lookup that fails for another reason stops the pass', async () => {
  const engine = fakeEngine({ 'GET /engine/api/v1/projects/staging-validate': { status: 502, text: 'bad gateway' } })
  await assert.rejects(ensureProject(engine.request, 'staging-validate'), /GET \/engine\/api\/v1\/projects\/staging-validate answered 502/)
  assert.equal(engine.calls.length, 1)
})

test('a refused creation stops the pass with the answer', async () => {
  const engine = fakeEngine({
    'GET /engine/api/v1/projects/staging-validate': { status: 404, text: '' },
    'POST /engine/api/v1/projects': { status: 402, text: '{"code":"projects-exceed-plan"}' },
  })
  await assert.rejects(ensureProject(engine.request, 'staging-validate'), /POST \/engine\/api\/v1\/projects answered 402: .*projects-exceed-plan/)
})

test('a project name is escaped in the path', async () => {
  const engine = fakeEngine({ 'GET /engine/api/v1/projects/a%2Fb': { status: 200, text: '{}' } })
  assert.equal(await ensureProject(engine.request, 'a/b'), 'exists')
})
