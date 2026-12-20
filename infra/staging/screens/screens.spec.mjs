// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Opens every screen of every console pillar listed in pillars.json, signed in as the
// validation identity (or signed out, in a fresh browser context, for the sign-in screens),
// runs the screen's main action (actions.mjs) and fails a screen on any 5xx response, any
// browser console error or uncaught exception, a redirect to the login page, the route
// crash screen, the 404 page or an action whose outcome does not show (#414).
import { test, expect } from '@playwright/test'
import { readFileSync } from 'node:fs'
import { randomBytes, randomUUID } from 'node:crypto'
import { createServer } from 'node:http'
import { probeSource, setUpProject, tearDownProject } from './project.mjs'
import { expand, redact, runAction } from './actions.mjs'

const { project: projectTemplate, pillars, expectedResponses = [] } = JSON.parse(readFileSync(new URL('./pillars.json', import.meta.url), 'utf8'))
// The 4xx answers the console shows as a state, listed in pillars.json with the reason. The
// browser logs them as failed resources; any other console error still fails the screen.
// One marked signedOut is accepted only on the screens that run signed out.
const isExpected = (text, url, signedOut) => {
  if (!url) return false
  const path = new URL(url).pathname
  return expected.some((e) => e.path === path && text.includes(`status of ${e.status}`) && (!e.signedOut || signedOut))
}
// The environment is named by whoever runs the pass: no address has a default.
const required = (name) => {
  const value = process.env[name]
  if (!value) throw new Error(`${name} is not set: infra/validate/validate.sh names the environment's addresses and identities`)
  return value.replace(/\/$/, '')
}
const base = required('SCREENS_BASE_URL')
const sessionFile = process.env.SCREENS_SESSION_FILE
if (!sessionFile) throw new Error('SCREENS_SESSION_FILE is not set: the pass needs the Kratos session of the validation identity')
const session = readFileSync(sessionFile, 'utf8').trim()
if (!session) throw new Error(`${sessionFile} is empty: the validation identity was not seeded`)
// The API counts the pass's calls against the validation identity: 1,000 reads a minute,
// shared with the two journey groups that act as the same identity while the pass runs
// (#416). After each screen the pass waits until its /engine calls fit this budget, under a
// third of the identity's reads.
const engineCallsPerMinute = Number(process.env.SCREENS_ENGINE_CALLS_PER_MINUTE || 300)
if (!(engineCallsPerMinute > 0)) throw new Error(`SCREENS_ENGINE_CALLS_PER_MINUTE must be a positive number, got ${process.env.SCREENS_ENGINE_CALLS_PER_MINUTE}`)
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms))
// The Kratos session cookie is set for the parent domain of the console's host.
const cookieDomain = new URL(base).hostname.replace(/^[^.]+/, '')


// The /engine calls of the current screen and when it started; the pass runs one worker.
const pace = { calls: 0, started: 0 }

// The values the actions' strings name. {run} tells this pass's throwaway objects apart
// from another run's; {password} is the password of the account the Registration screen
// creates and the Login screen signs in with, never written anywhere.
const vars = {
  // validate.sh picks the run and grants the address the Registration screen signs up with.
  run: process.env.SCREENS_RUN || randomBytes(4).toString('hex'),
  // The same in capitals, for names such as secret keys that only take capitals.
  get RUN() { return this.run.toUpperCase() },
  password: randomBytes(18).toString('base64url'),
  auth: required('SCREENS_AUTH_URL'),
  // The validation identity and the member identity of the Team and Members screens.
  identity: required('SCREENS_IDENTITY_EMAIL'),
  member_email: required('SCREENS_MEMBER_EMAIL'),
}
// The MCP server a client asks access to, as the resource of its authorization request.
vars.mcp_resource = encodeURIComponent(required('SCREENS_MCP_URL'))
// The pass's own project, screens-{run}: created with the probe app deployed before the first
// screen and deleted after the last (project.mjs, #1038).
const project = expand(projectTemplate, vars)
vars.project = project
const expected = expectedResponses.map((e) => ({ path: e.path.replaceAll('{project}', project), status: e.status, signedOut: Boolean(e.signedOut) }))
// The probe app of the journeys (infra/tests/livetest/dogfood/fixtures/env-probe), and how
// long its first deploy may take: a build pulls its base image, then the release syncs.
const probeDir = required('SCREENS_PROBE_DIR')
const setUpTimeout = Number(process.env.SCREENS_SETUP_TIMEOUT_MS || 15 * 60_000)
if (!(setUpTimeout > 0)) throw new Error(`SCREENS_SETUP_TIMEOUT_MS must be a positive number, got ${process.env.SCREENS_SETUP_TIMEOUT_MS}`)
// The one span the Sessions and Agents screens show: its ids and a second that ended now.
vars.trace = randomBytes(16).toString('hex')
vars.span = randomBytes(8).toString('hex')
vars.end_ns = `${Date.now()}000000`
vars.start_ns = `${Date.now() - 1000}000000`

// The calls the actions' setup and cleanup make, with the validation identity's session,
// as the screens' own calls do. A path is the console's, or a full URL of another host.
let api
const call = async (method, path, body, headers = {}, files) => {
  if (path.startsWith('/engine/')) pace.calls++
  // An unsafe method with a session cookie must come from the console's own origin.
  const unsafe = method === 'GET' ? {} : { 'Idempotency-Key': randomUUID(), Origin: base }
  const options = { method, headers: { ...unsafe, ...headers } }
  if (files) {
    const form = new FormData()
    for (const [name, value] of Object.entries(body ?? {})) form.append(name, value)
    for (const f of files) form.append(f.field, new Blob([f.content], { type: f.type }), f.name)
    options.multipart = form
  } else {
    options.data = body
  }
  const response = await api.fetch(path, options)
  return { status: response.status(), text: await response.text() }
}

// The pass's project, set up before the first screen: a setup that fails stops the pass
// there, with what went wrong, and not on the screens after it.
let projectCreated = false
test.beforeAll(async ({ playwright }) => {
  test.setTimeout(setUpTimeout + 60_000)
  api = await playwright.request.newContext({
    baseURL: base,
    extraHTTPHeaders: { Cookie: `ory_kratos_session=${session}`, Accept: 'application/json' },
  })
  projectCreated = true
  await setUpProject(call, project, probeSource(probeDir, project), { sleep, timeoutMs: setUpTimeout, pollMs: 5_000 })
  console.log(`the pass's project ${project} has the probe app as its active production release`)
})

// Runs after failed screens and a failed setup too, so the pass leaves no project behind.
test.afterAll(async () => {
  try {
    if (projectCreated) await tearDownProject(call, project)
  } finally {
    await api?.dispose()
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
    const path = screen.path
    test(`${pillar.label} / ${screen.name}${path ? ` (${path})` : ''}: ${screen.action.does}`, async ({ page: signedIn, browser }) => {
      // A screen whose action waits on something slow, such as a new database, says how long.
      if (screen.timeout) test.setTimeout(screen.timeout)
      // The sign-in screens run signed out, in a context with no session cookie.
      const context = screen.signedOut ? await browser.newContext() : null
      const page = context ? await context.newPage() : signedIn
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
        if (isExpected(message.text(), where, Boolean(screen.signedOut))) return
        problems.push(`console error: ${message.text().slice(0, 300)}${where ? ` (${where})` : ''}`)
      })
      page.on('pageerror', (error) => problems.push(`uncaught: ${String(error).slice(0, 300)}`))
      // Every URL the page asks for, for the actions that assert a redirect, and the writes
      // still in flight, which the page must not drop by leaving.
      const requested = []
      const writes = new Set()
      page.on('request', (request) => {
        requested.push(request.url())
        if (request.method() !== 'GET') writes.add(request)
      })
      for (const done of ['requestfinished', 'requestfailed']) page.on(done, (request) => writes.delete(request))
      // An action that leaves the console, such as the upgrade checkout, ends on a page
      // stubbed here: the pass asserts where the console sent the browser, not the page
      // of a third party.
      // A stub on a loopback port, such as an OAuth client's callback, is a server on that
      // port for the length of the screen: the browser reaches it through a redirect, which
      // a route does not intercept.
      const servers = []
      for (const stub of screen.stubs ?? []) {
        const loopback = /^http:\/\/127\.0\.0\.1:(\d+)\//.exec(stub)
        if (loopback) {
          const server = createServer((_, res) => res.writeHead(200, { 'Content-Type': 'text/html' }).end('<title>stub</title>'))
          await new Promise((resolve, reject) => server.once('error', reject).listen(Number(loopback[1]), '127.0.0.1', resolve))
          servers.push(server)
        } else {
          await page.route(stub, (route) => route.fulfill({ status: 200, contentType: 'text/html', body: '<title>stub</title>' }))
        }
      }

      // The screen opens once the action's setup has made what its path names.
      const open = async () => {
        if (!path) return
        await page.goto(base + expand(path, vars), { waitUntil: 'domcontentloaded' })
        // Screens with live streams (logs, status) never go idle; the wait is bounded.
        await page.waitForLoadState('networkidle', { timeout: 15_000 }).catch(() => {})
        if (!screen.signedOut) await expect(page, 'the session was not accepted').not.toHaveURL(/\/login(\?|$)/)
        // A standalone page, such as an artifact's /r/ page, has no console layout around it.
        if (!screen.signedOut && !screen.standalone) await expect(page.locator('main').first()).toBeVisible()
        await expect(page.getByRole('heading', { name: 'This page crashed' })).toHaveCount(0)
        await expect(page.getByText("That page doesn't exist")).toHaveCount(0)
      }

      try {
        // What the screen showed when the action failed, for the validate log. A screen
        // may be showing a secret it just made (a new API key, a database password), so
        // every long run of token characters is cut out first.
        const failed = async (error) => {
          const dialog = page.getByRole('dialog').first()
          const main = page.locator('main').first()
          const where = (await dialog.count().catch(() => 0)) > 0 ? dialog : (await main.count().catch(() => 0)) > 0 ? main : page.locator('body')
          const shown = await where.ariaSnapshot({ timeout: 5_000 }).catch(() => '(no snapshot)')
          error.message += `\nThe screen showed (${new URL(page.url()).pathname}):\n${redact(shown).slice(0, 3000)}`
        }
        const leave = async () => {
          if (await page.getByRole('heading', { name: 'This page crashed' }).count().catch(() => 0)) problems.push('the screen crashed during its action')
          // A screen may drop a row before its delete answers; leaving then would cancel it.
          for (let waited = 0; writes.size > 0 && waited < 15_000; waited += 100) await sleep(100)
          if (writes.size > 0) problems.push(`${writes.size} write(s) still unanswered after 15 seconds: ${[...writes].map((r) => `${r.method()} ${new URL(r.url()).pathname}`).join(', ')}`)
          await page.goto('about:blank').catch(() => {})
        }
        await runAction(screen.action, { page, expect, vars, base, call, open, requested, failed, leave })

        expect(problems, 'responses and console errors while the screen loaded and its action ran').toEqual([])
      } finally {
        await context?.close()
        for (const server of servers) await new Promise((resolve) => server.close(resolve))
      }
    })
  }
}
