// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// The project the {project} screens open. The pass owns it: it creates the project before
// the first screen, deploys the journeys' probe app to its production environment, and
// deletes it after the last screen. The pass used to read the journeys' staging-validate,
// which app-lifecycle deletes, so three screens depended on which journey ended last (#426,
// #1038).
//
// request(method, path, body, headers, files) calls the console with the validation
// identity's session and resolves to { status, text }; files, when given, make the call a
// multipart form. Any answer the setup does not expect throws, so a pass that cannot set up
// its project fails on that and not on the screens after it.

import { readFileSync, readdirSync } from 'node:fs'
import { join, relative } from 'node:path'
import { gzipSync } from 'node:zlib'

const manifestPath = '.loopzero/services.json'

// A tar archive of files ({ name, data } sorted by name): one ustar header and the data
// padded to 512 bytes for each, then two empty blocks.
function tar(files) {
  const blocks = []
  for (const { name, data } of files) {
    if (Buffer.byteLength(name) > 100) throw new Error(`${name} is too long for a tar header`)
    const header = Buffer.alloc(512)
    const field = (value, offset, length) => header.write(value, offset, length, 'ascii')
    field(name, 0, 100)
    field('0000644\0', 100, 8)
    field('0000000\0', 108, 8)
    field('0000000\0', 116, 8)
    field(`${data.length.toString(8).padStart(11, '0')}\0`, 124, 12)
    field('00000000000\0', 136, 12)
    field('        ', 148, 8)
    field('0', 156, 1)
    field('ustar\0', 257, 6)
    field('00', 263, 2)
    const sum = header.reduce((total, byte) => total + byte, 0)
    field(`${sum.toString(8).padStart(6, '0')}\0 `, 148, 8)
    blocks.push(header, data, Buffer.alloc((512 - (data.length % 512)) % 512))
  }
  blocks.push(Buffer.alloc(1024))
  return Buffer.concat(blocks)
}

// The source of the probe app in dir (infra/tests/livetest/dogfood/fixtures/env-probe) for a
// deploy to project: its manifest, naming project, since the API files a source under the
// project its manifest names; the bundle, a tar.gz of every file with that manifest; and the
// apps of a build request, from the manifest's services.
export function probeSource(dir, project) {
  const parsed = JSON.parse(readFileSync(join(dir, manifestPath), 'utf8'))
  parsed.project = project
  const manifest = Buffer.from(`${JSON.stringify(parsed, null, 2)}\n`)
  const files = readdirSync(dir, { recursive: true, withFileTypes: true })
    .filter((entry) => entry.isFile())
    .map((entry) => relative(dir, join(entry.parentPath, entry.name)))
    .sort()
    .map((name) => ({ name, data: name === manifestPath ? manifest : readFileSync(join(dir, name)) }))
  const apps = parsed.services.map(({ name, type, runtime, port, start }) => ({ name, type, runtime, port, start }))
  return { manifest, bundle: gzipSync(tar(files)), apps }
}

const short = (text) => text.slice(0, 300)

async function json(request, method, path, body, want, files) {
  const answer = await request(method, path, body, undefined, files)
  if (!want.includes(answer.status)) throw new Error(`${method} ${path} answered ${answer.status}: ${short(answer.text)}`)
  try {
    return JSON.parse(answer.text)
  } catch {
    throw new Error(`${method} ${path} answered no JSON: ${short(answer.text)}`)
  }
}

// The outcome of a build status, as the journeys read it (BuildOutcome in app_lifecycle.go).
function outcome(status) {
  const upper = String(status ?? '').toUpperCase()
  if (upper === 'SUCCEEDED') return 'succeeded'
  if (['FAILED', 'CANCELLED', 'CANCELED', 'TIMED_OUT', 'DEPLOY_FAILED', 'BUILD_FAILED'].includes(upper)) return 'failed'
  return 'running'
}

// Creates project, deploys source (probeSource) to its production environment and returns
// once the build's release is the active one there. The wait is bounded by timeoutMs; sleep
// and now are the clock, so a test can run it without waiting.
//
// It can run again in the same pass (#1058). The project's name carries the pass's run, so
// one that exists already is the pass's own: it is kept, and deployed to only when it has no
// active production release.
export async function setUpProject(request, project, source, { sleep, now = Date.now, timeoutMs, pollMs }) {
  const statusPath = `/engine/api/v1/projects/${encodeURIComponent(project)}/status?env=production`
  const created = await request('POST', '/engine/api/v1/projects', { name: project })
  if (created.status === 409 && /project-exists/i.test(created.text)) {
    const status = await json(request, 'GET', statusPath, undefined, [200])
    if (status.active_release) return
  } else if (created.status !== 200 && created.status !== 201) {
    throw new Error(`POST /engine/api/v1/projects answered ${created.status}: ${short(created.text)}`)
  }
  const files = [
    { field: 'services_json', name: 'services.json', type: 'application/json', content: source.manifest },
    { field: 'bundle', name: 'bundle.tar.gz', type: 'application/octet-stream', content: source.bundle },
  ]
  const uploaded = await json(request, 'POST', '/engine/api/v1/source/upload', undefined, [200, 201], files)
  // A build names only a source the answer pins: ch- and the digest of the archive the API
  // stored, with its size and apps.
  if (typeof uploaded !== 'object' || uploaded === null || typeof uploaded.source_digest !== 'string' || !/^[0-9a-f]{64}$/.test(uploaded.source_digest) || uploaded.commit_sha !== `ch-${uploaded.source_digest}` ||
      !Number.isSafeInteger(uploaded.source_size) || uploaded.source_size <= 0 || !Array.isArray(uploaded.apps) || !uploaded.apps.every((app) => typeof app === 'string')) {
    throw new Error(`POST /engine/api/v1/source/upload answered ${short(JSON.stringify(uploaded))}, which does not pin the archive the API stored`)
  }
  const submitted = await json(request, 'POST', '/engine/api/v1/builds',
    { project_id: project, environment: 'production', commit_sha: uploaded.commit_sha, apps: source.apps }, [200, 201, 202])
  const build = submitted.build_id
  if (!build) throw new Error('POST /engine/api/v1/builds answered no build_id')

  const deadline = now() + timeoutMs
  let last = 'no answer yet'
  for (;;) {
    const state = await json(request, 'GET', `/engine/api/v1/builds/${encodeURIComponent(build)}`, undefined, [200])
    const result = outcome(state.status)
    if (result === 'failed') {
      throw new Error(`build ${build} of the probe app in ${project} ended ${state.status}: ${short(String(state.error ?? ''))}`)
    }
    last = `build ${build} is ${state.status}`
    if (result === 'succeeded') {
      const status = await json(request, 'GET', statusPath, undefined, [200])
      if (status.active_release?.build_id === build) return
      last = `build ${build} succeeded; its release is not the active one yet`
    }
    if (now() + pollMs > deadline) {
      throw new Error(`the probe app in ${project} was not the active production release after ${Math.round(timeoutMs / 1000)} seconds: ${last}`)
    }
    await sleep(pollMs)
  }
}

// Deletes project. One already gone counts as deleted; the API deletes its environments in
// the background after it answers 202.
export async function tearDownProject(request, project) {
  const path = `/engine/api/v1/projects/${encodeURIComponent(project)}`
  const answer = await request('DELETE', path)
  if (![200, 202, 204, 404].includes(answer.status)) throw new Error(`DELETE ${path} answered ${answer.status}: ${short(answer.text)}`)
}
