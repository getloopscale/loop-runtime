// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Opens every screen of every console pillar listed in pillars.json, signed in as the
// validation identity, and fails a screen on any 5xx response, any browser console error
// or uncaught exception, a redirect to the login page, the route crash screen or the 404
// page (#414).
import { test, expect } from '@playwright/test'
import { readFileSync } from 'node:fs'
import { randomUUID } from 'node:crypto'
import { ensureProject } from './project.mjs'

const { project, pillars, expectedResponses = [] } = JSON.parse(readFileSync(new URL('./pillars.json', import.meta.url), 'utf8'))
// The 4xx answers the console shows as a state, listed in pillars.json with the reason. The
// browser logs them as failed resources; any other console error still fails the screen.
const expected = expectedResponses.map((e) => ({ path: e.path.replaceAll('{project}', project), status: e.status }))
const isExpected = (text, url) => {
  if (!url) return false
  const path = new URL(url).pathname
  return expected.some((e) => e.path === path && text.includes(`status of ${e.status}`))
}
const base = (process.env.SCREENS_BASE_URL || 'https://app.staging.getloopscale.com').replace(/\/$/, '')
const sessionFile = process.env.SCREENS_SESSION_FILE
if (!sessionFile) throw new Error('SCREENS_SESSION_FILE is not set: the pass needs the Kratos session of the validation identity')
const session = readFileSync(sessionFile, 'utf8').trim()
if (!session) throw new Error(`${sessionFile} is empty: the validation identity was not seeded`)
// The API's pre-auth limiter allows 120 calls a minute per address, and the whole pass is one
// address. After each screen the pass waits until its /engine calls fit this budget, half the
// limit, so the journeys' calls in the same window still fit (#416).
const engineCallsPerMinute = Number(process.env.SCREENS_ENGINE_CALLS_PER_MINUTE || 60)
if (!(engineCallsPerMinute > 0)) throw new Error(`SCREENS_ENGINE_CALLS_PER_MINUTE must be a positive number, got ${process.env.SCREENS_ENGINE_CALLS_PER_MINUTE}`)
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms))
// The Kratos session cookie is set for the parent domain of the console's host.
const cookieDomain = new URL(base).hostname.replace(/^[^.]+/, '')

// The /engine calls of the current screen and when it started; the pass runs one worker.
const pace = { calls: 0, started: 0 }

// The validation project, set up before the first screen (project.mjs, #426). The calls go
// through the console as the screens' own do, with the validation identity's session.
test.beforeAll(async ({ playwright }) => {
  const api = await playwright.request.newContext({
    baseURL: base,
    extraHTTPHeaders: { Cookie: `ory_kratos_session=${session}`, Accept: 'application/json' },
  })
  try {
    const request = async (method, path, body) => {
      // An unsafe method with a session cookie must come from the console's own origin.
      const headers = method === 'GET' ? {} : { 'Idempotency-Key': randomUUID(), Origin: base }
      const response = await api.fetch(path, { method, headers, data: body })
      return { status: response.status(), text: await response.text() }
    }
    const outcome = await ensureProject(request, project)
    if (outcome === 'created') console.log(`the validation project ${project} was missing and was created`)
  } finally {
    await api.dispose()
  }
})

test.beforeEach(async ({ context }) => {
  pace.calls = 0
  pace.started = Date.now()
  await context.addCookies([{
    name: 'ory_kratos_session', value: session, domain: cookieDomain, path: '/',
    secure: true, httpOnly: true, sameSite: 'Lax',
  }])
})

// Runs after a failed screen too: its calls count against the limit all the same.
test.afterEach(async () => {
  const wait = (pace.calls * 60_000) / engineCallsPerMinute - (Date.now() - pace.started)
  if (wait > 0) await sleep(wait)
})

for (const pillar of pillars) {
  for (const screen of pillar.screens) {
    const path = screen.path.replaceAll('{project}', project)
    test(`${pillar.label} / ${screen.name} (${path})`, async ({ page }) => {
      const problems = []
      page.on('request', (request) => {
        if (new URL(request.url()).pathname.startsWith('/engine/')) pace.calls++
      })
      page.on('response', (response) => {
        if (response.status() >= 500) problems.push(`${response.status()} ${response.request().method()} ${response.url()}`)
        if (response.status() === 429) problems.push(`429 ${response.request().method()} ${response.url()}: rate limited, the pass outran the API's per-address limit`)
      })
      page.on('console', (message) => {
        if (message.type() !== 'error') return
        // A failed resource load names no URL in its text; its location is the resource.
        const where = message.location()?.url
        if (isExpected(message.text(), where)) return
        problems.push(`console error: ${message.text().slice(0, 300)}${where ? ` (${where})` : ''}`)
      })
      page.on('pageerror', (error) => problems.push(`uncaught: ${String(error).slice(0, 300)}`))

      await page.goto(base + path, { waitUntil: 'domcontentloaded' })
      // Screens with live streams (logs, status) never go idle; the wait is bounded.
      await page.waitForLoadState('networkidle', { timeout: 15_000 }).catch(() => {})

      await expect(page, 'the session was not accepted').not.toHaveURL(/\/login(\?|$)/)
      await expect(page.getByRole('heading', { name: 'This page crashed' })).toHaveCount(0)
      await expect(page.getByText("That page doesn't exist")).toHaveCount(0)
      await expect(page.locator('main').first()).toBeVisible()
      expect(problems, 'responses and console errors while the screen loaded').toEqual([])
    })
  }
}
