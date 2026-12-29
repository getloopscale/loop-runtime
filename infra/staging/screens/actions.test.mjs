// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Behaviour of the action interpreter (actions.mjs), run by
// infra/tests/unit/staging_screens_test.go. A fake page records what the steps do.
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { expand, locate, namesThatMeet, problemsOf, runAction, runApi } from './actions.mjs'

// A page whose locators record the chain of calls that built them and what was done.
function fakePage({ failOn } = {}) {
  const done = []
  const locator = (chain) => ({
    chain,
    getByRole: (role, options) => locator([...chain, ['role', role, options?.name instanceof RegExp ? String(options.name) : options?.name]]),
    getByText: (text) => locator([...chain, ['text', String(text)]]),
    getByLabel: (text) => locator([...chain, ['label', String(text)]]),
    nth: (n) => locator([...chain, ['nth', n]]),
    click: async () => {
      if (failOn === 'click') throw new Error('the button is not there')
      done.push(['click', chain])
    },
    fill: async (value) => done.push(['fill', chain, value]),
  })
  const page = locator([])
  page.goto = async (url) => done.push(['goto', url])
  return { page, done }
}

// Playwright's expect, reduced to the assertions the interpreter uses.
const expect = (target) => ({
  toBeVisible: async () => target.done?.push?.(['see', target.chain]),
  toHaveCount: async () => {},
  toHaveURL: async () => {},
})

test('a variable is replaced, and one with no value fails instead of staying in the text', () => {
  assert.equal(expand('screens-{run}', { run: 'a1' }), 'screens-a1')
  assert.throws(() => expand('/sandboxes/{sandbox}', {}), /\{sandbox\} has no value/)
})

test('a variable can be cut to its first characters, as a minute of an ISO time', () => {
  assert.equal(expand('{latest:16}', { latest: '2026-12-11T13:05:42.123Z' }), '2026-12-11T13:05')
})

test('double braces stay as text, for a prompt template typed into a field', () => {
  assert.equal(expand('Hello {{product}} from {run}', { run: 'a1' }), 'Hello {{product}} from a1')
})

test('a cleanup finds the object it created by a field of a list, and stops quietly when it is gone', async () => {
  const { page } = fakePage()
  const calls = []
  const lists = [
    JSON.stringify({ webhooks: [{ id: 'w1', label: 'other' }, { id: 'w2', label: 'screens-a1' }] }),
    JSON.stringify({ webhooks: [{ id: 'w1', label: 'other' }] }),
  ]
  const call = async (method, path) => {
    calls.push(`${method} ${path}`)
    return method === 'GET' ? { status: 200, text: lists.shift() } : { status: 204, text: '' }
  }
  const action = {
    does: 'adds a webhook and deletes it',
    steps: [{ click: { role: 'button', name: 'Add webhook' } }, { see: { role: 'row', name: 'screens-{run}' } }],
    cleanup: [
      { api: 'GET /v1/dashboard/memory/webhooks', save: { hook: 'webhooks[label=screens-{run}].id' }, orStop: true },
      { api: 'DELETE /v1/dashboard/memory/webhooks/{hook}' },
    ],
  }
  await runAction(action, { page, expect, vars: { run: 'a1' }, base: '', call })
  assert.deepEqual(calls, ['GET /v1/dashboard/memory/webhooks', 'DELETE /v1/dashboard/memory/webhooks/w2'])
  calls.length = 0
  await runAction(action, { page, expect, vars: { run: 'a1' }, base: '', call })
  assert.deepEqual(calls, ['GET /v1/dashboard/memory/webhooks'])
})

test('a cleanup that names a list the answer does not have fails instead of stopping quietly', async () => {
  const { page } = fakePage()
  const call = async (method) => (method === 'GET' ? { status: 200, text: '{"items":[]}' } : { status: 204, text: '' })
  await assert.rejects(runAction({
    does: 'adds a collection and deletes it',
    steps: [{ click: { role: 'button', name: 'New collection' } }, { see: { role: 'row', name: 'screens-a1' } }],
    cleanup: [{ api: 'GET /v1/dashboard/rag/collections', save: { c: 'collections[name=screens-a1].id' }, orStop: true }],
  }, { page, expect, vars: {}, base: '', call }), /cleanup failed: .*collections\[name=screens-a1\] names no list/)
})

test('the screen opens after setup, so its path may name what setup saved', async () => {
  const { page } = fakePage()
  const order = []
  const call = async () => {
    order.push('setup')
    return { status: 201, text: '{"id":"sb-1"}' }
  }
  await runAction({
    does: 'opens the sandbox',
    setup: [{ api: 'POST /v1/sandboxes', save: { sandbox: 'id' } }],
    steps: [{ click: { role: 'tab', name: 'Logs' } }, { see: { text: 'No output yet' } }],
  }, { page, expect, vars: {}, base: '', call, open: async () => order.push('open') })
  assert.deepEqual(order, ['setup', 'open'])
})

test('a locator is found by role and accessible name, within another, and a /name/ is a regexp', () => {
  const { page } = fakePage()
  const found = locate(page, { role: 'row', name: '/screens-{run}/', within: { role: 'table' } }, { run: 'a1' })
  assert.deepEqual(found.chain, [['role', 'table', undefined], ['role', 'row', '/screens-a1/']])
})

test('an action that only opens the screen is refused', () => {
  const problems = problemsOf({ does: 'opens', steps: [{ see: { role: 'heading', name: 'Secrets' } }] })
  assert.ok(problems.some((p) => p.includes('only looks')), problems.join('\n'))
})

test('an action that does not end on a visible outcome is refused', () => {
  const problems = problemsOf({ does: 'clicks', steps: [{ click: { role: 'button', name: 'Add' } }] })
  assert.ok(problems.some((p) => p.includes('does not end on an assertion')), problems.join('\n'))
})

test('an action that creates an object must name it screens- and clean it up', () => {
  const problems = problemsOf({
    does: 'adds a secret',
    steps: [
      { fill: { label: 'Name' }, with: 'probe', creates: true },
      { click: { role: 'button', name: 'Save' } },
      { see: { role: 'row', name: 'probe' } },
    ],
  })
  assert.ok(problems.some((p) => p.includes('does not start with screens-')), problems.join('\n'))
  assert.ok(problems.some((p) => p.includes('has no cleanup')), problems.join('\n'))
})

test('the cleanup runs when a step fails, and the step failure is what the action reports', async () => {
  const { page } = fakePage({ failOn: 'click' })
  const calls = []
  const call = async (method, path) => {
    calls.push(`${method} ${path}`)
    return { status: 204, text: '' }
  }
  const action = {
    does: 'adds a secret and deletes it',
    steps: [{ click: { role: 'button', name: 'Add secret' } }, { see: { role: 'row', name: 'screens-{run}' } }],
    cleanup: [{ api: 'DELETE /engine/api/v1/projects/{project}/secrets/screens-{run}' }],
  }
  await assert.rejects(
    runAction(action, { page, expect, vars: { run: 'a1', project: 'p' }, base: 'https://console', call }),
    /the button is not there/,
  )
  assert.deepEqual(calls, ['DELETE /engine/api/v1/projects/p/secrets/screens-a1'])
})

test('a setup step saves a value of its answer for the steps after it', async () => {
  const { page, done } = fakePage()
  const call = async () => ({ status: 201, text: JSON.stringify({ sandbox: { id: 'sb-1' } }) })
  const vars = { run: 'a1' }
  await runAction({
    does: 'opens the sandbox',
    setup: [{ api: 'POST /v1/sandboxes', body: { template: 'base' }, save: { sandbox: 'sandbox.id' } }],
    steps: [{ goto: '/sandboxes/{sandbox}' }, { click: { role: 'tab', name: 'Files' } }, { see: { role: 'heading', name: '{sandbox}' } }],
  }, { page, expect, vars, base: 'https://console', call })
  assert.equal(vars.sandbox, 'sb-1')
  assert.deepEqual(done[0], ['goto', 'https://console/sandboxes/sb-1'])
})

// The sandbox screens create their sandbox the way the deployment allows: the firecracker
// driver boots its own root filesystem and answers 400 to a create that names an image.
async function sandboxCreateBody(capabilities) {
  const { pillars } = JSON.parse(readFileSync(new URL('./pillars.json', import.meta.url), 'utf8'))
  const screen = pillars.find((p) => p.id === 'sandboxes').screens.find((s) => s.name === 'Sandboxes')
  const sent = {}
  const call = async (method, path, body) => {
    if (method === 'GET' && path === '/v1/capabilities') return { status: 200, text: JSON.stringify(capabilities) }
    sent[`${method} ${path}`] = body
    return { status: 201, text: JSON.stringify({ id: 'sb-1' }) }
  }
  const vars = { run: 'a1' }
  for (const step of screen.action.setup) await runApi(step, call, vars)
  return sent['POST /v1/sandboxes']
}

test('the sandbox screens leave the image out where the deployment runs no images', async () => {
  const body = await sandboxCreateBody({ capabilities: ['exec'], images: { supported: false } })
  assert.ok(body, 'the setup creates a sandbox')
  assert.equal(Object.hasOwn(body, 'image'), false, `the create names an image: ${JSON.stringify(body)}`)
})

test('the sandbox screens name the image where the deployment runs images', async () => {
  const body = await sandboxCreateBody({ capabilities: ['exec'], images: { supported: true, allowed: ['python:3.12-slim'] } })
  assert.equal(body.image, 'python:3.12-slim')
})

test('a body field sent only when a saved flag is true fails when the flag was never saved', async () => {
  const call = async () => ({ status: 201, text: '{}' })
  await assert.rejects(
    runApi({ api: 'POST /v1/sandboxes', body: { image: 'x' }, sendIf: { image: 'images' } }, call, {}),
    /\{images\} has no value/,
  )
})

test('an answer quoted in an error has its secrets cut out', async () => {
  const call = async () => ({ status: 200, text: '{"password":"BHBteQTKVewOVeSRx29WjHDF05Rc","host":"db.example"}' })
  await assert.rejects(runApi({ api: 'POST /v1/dashboard/databases', status: [201] }, call, {}), (error) => {
    assert.doesNotMatch(error.message, /BHBteQTKVewOVeSRx29WjHDF05Rc/)
    assert.match(error.message, /answered 200, want 201/)
    return true
  })
})

test('a setup answer outside the expected statuses stops the action before the screen', async () => {
  const { page, done } = fakePage()
  const call = async () => ({ status: 500, text: 'boom' })
  await assert.rejects(
    runAction({ does: 'x', setup: [{ api: 'POST /v1/artifacts' }], steps: [{ click: { role: 'button', name: 'Open' } }, { see: { text: 'x' } }] },
      { page, expect, vars: {}, base: 'https://console', call }),
    /POST \/v1\/artifacts answered 500/,
  )
  assert.deepEqual(done, [])
})

test('a pkce setup step gives an S256 challenge and a state to the steps after it', async () => {
  const { page, done } = fakePage()
  const vars = {}
  await runAction({
    does: 'opens the consent screen',
    setup: [{ pkce: 'mcp' }],
    steps: [{ goto: '/authorize?code_challenge={mcp_challenge}&state={mcp_state}' }, { click: { role: 'button', name: 'Deny' } }, { url: 'error=access_denied' }],
  }, { page, expect, vars, base: '', call: async () => ({ status: 200, text: '' }) })
  assert.match(vars.mcp_challenge, /^[A-Za-z0-9_-]{43}$/)
  assert.match(vars.mcp_state, /^[0-9a-f]{32}$/)
  assert.equal(done[0][1], `/authorize?code_challenge=${vars.mcp_challenge}&state=${vars.mcp_state}`)
})

// Every action pillars.json declares is sound, so a typo fails here and not on staging.
test('every action in pillars.json is sound', () => {
  const { pillars } = JSON.parse(readFileSync(new URL('./pillars.json', import.meta.url), 'utf8'))
  const problems = []
  for (const pillar of pillars) {
    for (const screen of pillar.screens) {
      for (const p of problemsOf(screen.action)) problems.push(`${pillar.id} / ${screen.name}: ${p}`)
    }
  }
  assert.deepEqual(problems, [])
})

// The API refuses an environment whose namespace, loop-runtime-<tenant>-<project>-<env>,
// passes 63 characters (#434, #1058). Tenants are tn- and 16 hex characters. Every project
// the pass creates gets production; the environments the actions create belong to the
// project of the screen they run on. The names come from pillars.json, so a new screen that
// creates a project or an environment is checked too.
test('every project and environment the pass creates fits the namespace the API accepts', () => {
  const pillars = JSON.parse(readFileSync(new URL('./pillars.json', import.meta.url), 'utf8'))
  const vars = new Proxy({ run: 'd08666c2', RUN: 'D08666C2' }, { get: (known, name) => known[name] ?? 'x' })
  const passProject = expand(pillars.project, vars)
  const environments = new Map([[passProject, new Set(['production'])]])
  const created = (step, dialog, api) => {
    if (step.fill !== undefined && step.creates && step.fill.within?.name === dialog) return expand(step.with, vars)
    if (step.api !== undefined && api.test(step.api) && step.body?.name) return expand(step.body.name, vars)
    return undefined
  }
  for (const screen of pillars.pillars.flatMap((p) => p.screens)) {
    for (const step of [...(screen.action.setup ?? []), ...screen.action.steps]) {
      const project = created(step, 'New project', /^POST \/engine\/api\/v1\/projects$/)
      if (project) environments.set(project, new Set([...(environments.get(project) ?? []), 'production']))
      const environment = created(step, 'New environment', /^POST \/engine\/api\/v1\/projects\/[^/]+\/environments$/)
      if (environment) {
        assert.ok(screen.path?.includes('{project}'), `${screen.name} creates an environment outside the pass project; name its project here`)
        environments.get(passProject).add(environment)
      }
    }
  }
  assert.ok(environments.size > 1 && environments.get(passProject).size > 1, 'the test found no project or environment an action creates')
  for (const [project, names] of environments) {
    for (const name of names) {
      const namespace = `loop-runtime-tn-0123456789abcdef-${project}-${name}`
      assert.ok(namespace.length <= 63, `${namespace} has ${namespace.length} characters, the API refuses more than 63`)
    }
  }
})

// #1038: the pass read the project staging-validate, which the app-lifecycle journey deletes.
// It owns its project now: a name of this run with the screens- prefix, which no journey
// touches and no other screen creates or deletes.
test('the pass project is its own and no screen creates or deletes it', () => {
  const pillars = JSON.parse(readFileSync(new URL('./pillars.json', import.meta.url), 'utf8'))
  // Every other value an action names stands in as x.
  const vars = new Proxy({ run: 'd08666c2', RUN: 'D08666C2' }, { get: (known, name) => known[name] ?? 'x' })
  assert.equal(expand(pillars.project, vars), 'screens-d08666c2')
  const project = expand(pillars.project, vars)
  for (const screen of pillars.pillars.flatMap((p) => p.screens)) {
    for (const step of [...screen.action.steps, ...(screen.action.cleanup ?? [])]) {
      if (step.creates && step.fill?.within?.name === 'New project') assert.notEqual(expand(step.with, vars), project, `${screen.name} creates the pass project`)
      if (step.api?.startsWith('DELETE /engine/api/v1/projects/')) {
        assert.notEqual(expand(step.api, new Proxy({ project }, { get: (known, name) => known[name] ?? vars[name] })), `DELETE /engine/api/v1/projects/${project}`, `${screen.name} deletes the pass project`)
      }
    }
  }
})

// The pillars run side by side, so no two of them may meet on a name in one list (namesThatMeet).
test('no two pillars that write to one list meet on a name in it', () => {
  const { pillars } = JSON.parse(readFileSync(new URL('./pillars.json', import.meta.url), 'utf8'))
  assert.deepEqual(namesThatMeet(pillars), [])
})

// The check above sees a meeting: two pillars that make "screens-{run}" and
// "screens-{run}-settings" in one list.
test('the name check sees two pillars that meet in one list', () => {
  const hook = (label) => ({
    steps: [{ fill: { role: 'textbox', name: 'Label' }, with: label, creates: true }, { see: { text: label } }],
    cleanup: [{ api: 'DELETE /v1/settings/webhooks/{hook}' }],
  })
  const pillars = [
    { id: 'a', screens: [{ name: 'A', action: hook('screens-{run}') }] },
    { id: 'b', screens: [{ name: 'B', action: hook('screens-{run}-settings') }] },
  ]
  assert.deepEqual(namesThatMeet(pillars), ['a/A looks for "screens-{run}" in /v1/settings/webhooks/{}, where b/B makes "screens-{run}-settings"'])
})
