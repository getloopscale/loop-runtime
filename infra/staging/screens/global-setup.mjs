// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Runs once before the screen pass, in Playwright's main process, and returns the teardown
// that runs once after it. Playwright starts a new worker after a failed screen and runs the
// spec's beforeAll and afterAll again in it, so a project set up there was deleted and made
// again after every failure, and the second setup stopped every later screen (#1058).
//
// It fixes the values every worker must share: the run, which names the pass's project and
// the account the Registration screen signs up, and that account's password, which the Login
// screen types. Then it creates the pass's project with the probe app as its active
// production release (project.mjs, #1038). A setup that fails stops the pass here, with what
// went wrong, and not on the screens after it.
import { request } from '@playwright/test'
import { randomBytes } from 'node:crypto'
import { readFileSync } from 'node:fs'
import { expand } from './actions.mjs'
import { engineCall } from './engine.mjs'
import { probeSource, setUpProject, tearDownProject } from './project.mjs'

const required = (name) => {
  const value = process.env[name]
  if (!value) throw new Error(`${name} is not set: infra/validate/validate.sh names the environment's addresses, identities and fixtures`)
  return value
}

export default async function globalSetup() {
  // validate.sh picks the run and grants the address the Registration screen signs up with.
  process.env.SCREENS_RUN ||= randomBytes(4).toString('hex')
  process.env.SCREENS_PASSWORD ||= randomBytes(18).toString('base64url')
  const { project: template } = JSON.parse(readFileSync(new URL('./pillars.json', import.meta.url), 'utf8'))
  const project = expand(template, { run: process.env.SCREENS_RUN })
  const base = required('SCREENS_BASE_URL').replace(/\/$/, '')
  const session = readFileSync(required('SCREENS_SESSION_FILE'), 'utf8').trim()
  if (!session) throw new Error(`${process.env.SCREENS_SESSION_FILE} is empty: the validation identity was not seeded`)
  // How long the first deploy may take: a build pulls its base image, then the release syncs.
  const timeoutMs = Number(process.env.SCREENS_SETUP_TIMEOUT_MS || 15 * 60_000)
  if (!(timeoutMs > 0)) throw new Error(`SCREENS_SETUP_TIMEOUT_MS must be a positive number, got ${process.env.SCREENS_SETUP_TIMEOUT_MS}`)
  // The probe app of the journeys (infra/tests/livetest/dogfood/fixtures/env-probe).
  const source = probeSource(required('SCREENS_PROBE_DIR'), project)

  const api = await request.newContext({
    baseURL: base,
    extraHTTPHeaders: { Cookie: `ory_kratos_session=${session}`, Accept: 'application/json' },
  })
  const call = engineCall(() => api, base)
  const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms))
  try {
    await setUpProject(call, project, source, { sleep, timeoutMs, pollMs: 5_000 })
  } catch (error) {
    // The teardown below is never returned, so the project a failed setup made goes now.
    await tearDownProject(call, project).catch((cleanup) => { error.message += `\nthe project was not deleted either: ${cleanup.message}` })
    await api.dispose()
    throw error
  }
  console.log(`the pass's project ${project} has the probe app as its active production release`)
  // Runs once after the last screen, whatever the screens did.
  return async () => {
    try {
      await tearDownProject(call, project)
    } finally {
      await api.dispose()
    }
  }
}
