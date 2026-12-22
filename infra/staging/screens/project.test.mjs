// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Behaviour of the screen pass's own project (project.mjs), run by
// infra/tests/unit/staging_screens_test.go.
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { mkdtempSync, readFileSync, readdirSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join, relative } from 'node:path'
import { probeSource, setUpProject, tearDownProject } from './project.mjs'

const probeDir = new URL('../../tests/livetest/dogfood/fixtures/env-probe/', import.meta.url).pathname
const project = 'screens-d08666c2'

// A stand-in for the console's /engine routes: answers from `routes` by "METHOD path", where
// an answer may be a list served in order (the last one repeats), and records every call.
function fakeEngine(routes) {
  const calls = []
  const request = async (method, path, body, headers, files) => {
    calls.push({ method, path, body, files })
    let answer = routes[`${method} ${path}`]
    if (!answer) throw new Error(`unexpected call ${method} ${path}`)
    if (Array.isArray(answer)) answer = answer.length > 1 ? answer.shift() : answer[0]
    return { status: answer.status, text: typeof answer.json === 'object' ? JSON.stringify(answer.json) : answer.text ?? '' }
  }
  return { calls, request }
}

// A clock that only moves when the code under test sleeps.
function fakeClock() {
  let ms = 0
  return { now: () => ms, sleep: async (wait) => { ms += wait } }
}

const digest = 'ab'.repeat(32)
const sourceID = `ch-${digest}`
const statusPath = `/engine/api/v1/projects/${project}/status?env=production`
const deployRoutes = (overrides = {}) => ({
  'POST /engine/api/v1/projects': { status: 201, json: { name: project, team: 'tn-x' } },
  'POST /engine/api/v1/source/upload': { status: 201, json: { commit_sha: sourceID, source_digest: digest, source_size: 42, apps: ['app'] } },
  'POST /engine/api/v1/builds': { status: 202, json: { build_id: 'b-1' } },
  'GET /engine/api/v1/builds/b-1': [{ status: 200, json: { status: 'BUILDING' } }, { status: 200, json: { status: 'SUCCEEDED' } }],
  [`GET ${statusPath}`]: [{ status: 200, json: { active_release: null } }, { status: 200, json: { active_release: { id: 'r-1', build_id: 'b-1', status: 'ACTIVE' } } }],
  ...overrides,
})

test('the probe app source names the pass project and carries every file of the fixture', () => {
  const source = probeSource(probeDir, project)
  assert.equal(JSON.parse(source.manifest.toString()).project, project)
  const out = mkdtempSync(join(tmpdir(), 'probe-'))
  execFileSync('tar', ['-xzf', '-', '-C', out], { input: source.bundle })
  const files = readdirSync(out, { recursive: true, withFileTypes: true }).filter((d) => d.isFile()).map((d) => relative(out, join(d.parentPath, d.name)))
  assert.deepEqual(files.sort(), ['.loopzero/services.json', 'package-lock.json', 'package.json', 'server.js'])
  assert.equal(readFileSync(join(out, 'server.js'), 'utf8'), readFileSync(join(probeDir, 'server.js'), 'utf8'))
  assert.equal(JSON.parse(readFileSync(join(out, '.loopzero/services.json'), 'utf8')).project, project)
  assert.deepEqual(source.apps, [{ name: 'app', type: 'server', runtime: 'node', port: 3000, start: 'node server.js' }])
})

// #1038: the pass read the deploy of staging-validate, which app-lifecycle deletes. It now
// creates its own project and deploys the probe app there before the first screen.
test('the pass creates its project and waits until the probe app is the active production release', async () => {
  const engine = fakeEngine(deployRoutes())
  const clock = fakeClock()
  const source = probeSource(probeDir, project)
  await setUpProject(engine.request, project, source, { ...clock, timeoutMs: 60_000, pollMs: 5_000 })
  assert.deepEqual(engine.calls[0], { method: 'POST', path: '/engine/api/v1/projects', body: { name: project }, files: undefined })
  const upload = engine.calls[1]
  assert.equal(upload.path, '/engine/api/v1/source/upload')
  assert.deepEqual(upload.files.map((f) => f.field), ['services_json', 'bundle'], 'the API refuses a bundle sent before its manifest')
  assert.deepEqual(engine.calls[2].body, { project_id: project, environment: 'production', commit_sha: sourceID, apps: source.apps })
  assert.equal(engine.calls.at(-1).path, statusPath)
})

// #1058: Playwright runs the setup again after a worker restarts, and the second run got
// 409 project-exists, so every later screen was skipped. A project of the same run is the
// pass's own: it is reused, and only deployed to when it has no active release.
test('a project this pass already made is reused, and its active release is kept', async () => {
  const engine = fakeEngine({
    'POST /engine/api/v1/projects': { status: 409, json: { code: 'project-exists' } },
    [`GET ${statusPath}`]: { status: 200, json: { active_release: { id: 'r-1', build_id: 'b-0', status: 'ACTIVE' } } },
  })
  await setUpProject(engine.request, project, probeSource(probeDir, project), { ...fakeClock(), timeoutMs: 60_000, pollMs: 5_000 })
  assert.deepEqual(engine.calls.map((c) => `${c.method} ${c.path}`), ['POST /engine/api/v1/projects', `GET ${statusPath}`])
})

test('a project this pass already made with no active release gets the probe app', async () => {
  const engine = fakeEngine(deployRoutes({
    'POST /engine/api/v1/projects': { status: 409, json: { code: 'project-exists' } },
  }))
  await setUpProject(engine.request, project, probeSource(probeDir, project), { ...fakeClock(), timeoutMs: 60_000, pollMs: 5_000 })
  assert.ok(engine.calls.some((c) => c.path === '/engine/api/v1/builds'), 'no build was submitted')
})

// The pass builds only a source the upload answer pins: ch- and the digest of the archive
// the API stored, with its size and apps. Any other answer stops the setup with no build.
for (const [name, answer] of Object.entries({
  'a commit_sha alone': { commit_sha: 'src-1' },
  'a reference of another digest': { commit_sha: `ch-${'cd'.repeat(32)}`, source_digest: digest, source_size: 42, apps: ['app'] },
  'no size': { commit_sha: sourceID, source_digest: digest, apps: ['app'] },
  'a size of zero': { commit_sha: sourceID, source_digest: digest, source_size: 0, apps: ['app'] },
  'no apps': { commit_sha: sourceID, source_digest: digest, source_size: 42 },
  'an app that is null': { commit_sha: sourceID, source_digest: digest, source_size: 42, apps: [null] },
  'an app that is a number': { commit_sha: sourceID, source_digest: digest, source_size: 42, apps: [1] },
  'a digest that is a list': { commit_sha: sourceID, source_digest: [digest], source_size: 42, apps: ['app'] },
})) {
  test(`an upload answer with ${name} stops the setup before a build`, async () => {
    const engine = fakeEngine(deployRoutes({ 'POST /engine/api/v1/source/upload': { status: 200, json: answer } }))
    await assert.rejects(setUpProject(engine.request, project, probeSource(probeDir, project), { ...fakeClock(), timeoutMs: 60_000, pollMs: 5_000 }),
      /does not pin the archive the API stored/)
    assert.ok(!engine.calls.some((c) => c.path === '/engine/api/v1/builds'), 'a build was submitted')
  })
}

test('a failed build stops the setup with the build error', async () => {
  const engine = fakeEngine(deployRoutes({ 'GET /engine/api/v1/builds/b-1': { status: 200, json: { status: 'BUILD_FAILED', error: 'npm ci exited 1' } } }))
  await assert.rejects(setUpProject(engine.request, project, probeSource(probeDir, project), { ...fakeClock(), timeoutMs: 60_000, pollMs: 5_000 }),
    /build b-1 of the probe app in screens-d08666c2 ended BUILD_FAILED: npm ci exited 1/)
})

test('a release that never becomes active stops the setup once the time is up', async () => {
  const engine = fakeEngine(deployRoutes({ [`GET ${statusPath}`]: { status: 200, json: { active_release: null } } }))
  const clock = fakeClock()
  await assert.rejects(setUpProject(engine.request, project, probeSource(probeDir, project), { ...clock, timeoutMs: 60_000, pollMs: 5_000 }),
    /the probe app in screens-d08666c2 was not the active production release after 60 seconds/)
  assert.ok(clock.now() <= 65_000, `the setup waited ${clock.now()} ms`)
})

test('a refused creation stops the setup with the answer', async () => {
  const engine = fakeEngine({ 'POST /engine/api/v1/projects': { status: 402, text: '{"code":"projects-exceed-plan"}' } })
  await assert.rejects(setUpProject(engine.request, project, probeSource(probeDir, project), { ...fakeClock(), timeoutMs: 60_000, pollMs: 5_000 }),
    /POST \/engine\/api\/v1\/projects answered 402: .*projects-exceed-plan/)
  assert.equal(engine.calls.length, 1)
})

test('the teardown deletes the project, and one already gone counts as deleted', async () => {
  for (const status of [202, 404]) {
    const engine = fakeEngine({ [`DELETE /engine/api/v1/projects/${project}`]: { status, text: '' } })
    await tearDownProject(engine.request, project)
    assert.equal(engine.calls.length, 1)
  }
})

test('a teardown the API refuses fails with the answer', async () => {
  const engine = fakeEngine({ [`DELETE /engine/api/v1/projects/${project}`]: { status: 500, text: 'boom' } })
  await assert.rejects(tearDownProject(engine.request, project), /DELETE \/engine\/api\/v1\/projects\/screens-d08666c2 answered 500: boom/)
})
