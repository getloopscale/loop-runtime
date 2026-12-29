// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// The main action of a screen, as pillars.json declares it (#414): data, read by one
// interpreter, so a screen gains or changes its action without a branch in the spec.
//
// An action is { does, setup?, steps, cleanup? }:
//   does     what the action proves, in a sentence; the test title carries it.
//   setup    api steps run before the screen opens (the object a detail screen shows).
//   steps    browser steps, then at least one assertion of a visible outcome.
//   cleanup  api steps run after the steps, whether they passed or failed, so a failed
//            action leaves nothing behind on the shared staging.
//
// Steps, each an object with one verb:
//   {"goto": "/path"}                         open a console path, or a full URL
//   {"click": L}  {"check": L}                act on the element L locates
//   {"fill": L, "with": "text"}               type into a field
//   {"select": L, "option": "label"}          choose an option of a select
//   {"press": "Enter", "in": L}               press a key in an element
//   {"see": L}  {"gone": L}                   assert L is visible, or not there
//   {"url": "regexp"}                         assert the page's URL
//   {"requested": "regexp"}                   assert the page asked for a URL, such as a
//                                             redirect to an OAuth client's loopback
//                                             callback, where nothing answers
//   {"read": L, "as": "name"}                 keep the text of L as {name}, for a name the
//                                             console generates and a later step types
//   {"api": "METHOD /path", "body": {...}, "headers": {...}, "status": [201],
//    "save": {"var": "a.b"}}                  call the console with the session, or
//                                             another host when the path is a full URL
//                                             (setup and cleanup only)
//                                             "files": [{"field", "name", "type", "content"}]
//                                             sends a multipart form instead of "body",
//                                             with "body" as its plain fields
//                                             "sendIf": {"field": "flag"} keeps a field of
//                                             "body" only when {flag}, saved by an earlier
//                                             step, is true, such as an image only where
//                                             GET /v1/capabilities says images.supported
//   {"pkce": "name"}                          set {name_challenge} and {name_state} for an
//                                             OAuth authorization request (setup only)
// A locator L is {"role", "name", "exact"?} or {"text"}, {"title"} or {"label"}, optionally with
// "within": L for the element to search in, "nth" for one of several matches and
// "hasText" to keep the matches that contain a text, and "frame": L to search inside an
// iframe. A role locator also takes the ARIA
// states Playwright matches on: "level", "checked", "selected", "pressed", "expanded". A
// name written /like this/ is a regular expression.
//
// Strings may name variables in braces, {project} or {run}; a name that is not set is an
// error, never left in the text. Double braces, {{like this}}, are literal text. {name:16}
// is the first 16 characters of the value, such as the minute of an ISO time for a
// datetime-local field.
//
// A save path is dotted, "database.id", and a list item may be picked by a field:
// "webhooks[label=screens-{run}].id". A cleanup step with "orStop": true ends the cleanup
// quietly when what it saves is not there: the object was never created, or the steps
// already deleted it.

import { createHash, randomBytes } from 'node:crypto'

const verbs = ['goto', 'click', 'check', 'fill', 'select', 'press', 'see', 'gone', 'url', 'requested', 'read', 'api', 'pkce']
const assertions = ['see', 'gone', 'url', 'requested']

// The verb of a step, or an error naming the step.
export function verbOf(step) {
  const found = verbs.filter((v) => Object.hasOwn(step ?? {}, v))
  if (found.length !== 1) throw new Error(`step ${JSON.stringify(step)} needs exactly one of ${verbs.join(', ')}`)
  return found[0]
}

// Replaces each {name} in text with vars[name], and fails on a name with no value.
export function expand(text, vars) {
  if (typeof text !== 'string') return text
  return text.replace(/(?<!\{)\{([a-zA-Z][\w.]*)(?::(\d+))?\}(?!\})/g, (whole, name, length) => {
    if (vars[name] === undefined || vars[name] === null || vars[name] === '') {
      throw new Error(`${whole} has no value; set it in an earlier setup step`)
    }
    const value = String(vars[name])
    return length === undefined ? value : value.slice(0, Number(length))
  })
}

// expand applied to every string of a JSON value.
export function expandAll(value, vars) {
  if (typeof value === 'string') return expand(value, vars)
  if (Array.isArray(value)) return value.map((v) => expandAll(v, vars))
  if (value && typeof value === 'object') {
    return Object.fromEntries(Object.entries(value).map(([k, v]) => [k, expandAll(v, vars)]))
  }
  return value
}

// "/x/i" is a regular expression, anything else a plain name.
export function nameOf(text) {
  const m = /^\/(.+)\/([a-z]*)$/s.exec(text ?? '')
  return m ? new RegExp(m[1], m[2]) : text
}

// The Playwright locator for L under root (a page or a locator).
export function locate(root, spec, vars) {
  if (!spec || typeof spec !== 'object') throw new Error(`locator ${JSON.stringify(spec)} is not an object`)
  let scope = spec.within ? locate(root, spec.within, vars) : root
  // "frame": L searches inside the document of the iframe L locates.
  if (spec.frame) scope = locate(scope, spec.frame, vars).contentFrame()
  let found
  if (spec.role) {
    const options = {}
    if (spec.name !== undefined) options.name = nameOf(expand(spec.name, vars))
    if (spec.exact) options.exact = true
    for (const state of ['level', 'checked', 'selected', 'pressed', 'expanded']) {
      if (spec[state] !== undefined) options[state] = spec[state]
    }
    found = scope.getByRole(spec.role, options)
  } else if (spec.text !== undefined) {
    found = scope.getByText(nameOf(expand(spec.text, vars)), spec.exact ? { exact: true } : undefined)
  } else if (spec.title !== undefined) {
    found = scope.getByTitle(nameOf(expand(spec.title, vars)), spec.exact ? { exact: true } : undefined)
  } else if (spec.label !== undefined) {
    found = scope.getByLabel(nameOf(expand(spec.label, vars)), spec.exact ? { exact: true } : undefined)
  } else {
    throw new Error(`locator ${JSON.stringify(spec)} needs a role, a text, a title or a label`)
  }
  if (spec.hasText !== undefined) found = found.filter({ hasText: nameOf(expand(spec.hasText, vars)) })
  return spec.nth === undefined ? found : found.nth(spec.nth)
}

// The value at a dotted path of a JSON answer: "database.id", "items.0.name".
export function pick(value, path) {
  return path.split('.').reduce((v, key) => {
    if (v === undefined || v === null) return undefined
    const m = /^(\w*)\[(\w+)=([^\]]*)\]$/.exec(key)
    if (!m) return v[key]
    const list = m[1] ? v[m[1]] : v
    // A list that is not there is a wrong path, not an object already gone.
    if (!Array.isArray(list)) throw new Error(`${key} names no list in the answer`)
    return list.find((item) => String(item?.[m[2]]) === m[3])
  }, value)
}

// An answer quoted in an error may carry a secret the call just made (a database password,
// a connection string, an API key): every long run of token characters is cut out.
export const redact = (text) => text.replace(/[A-Za-z0-9+=_.~-]{20,}/g, '[redacted]')

// Thrown by a cleanup step marked orStop whose value is not there.
class NothingToClean extends Error {}

// Checks an action's shape, so pillars.json fails its unit test and not the staging run.
// Returns the list of problems, empty when the action is sound.
export function problemsOf(action) {
  const problems = []
  if (!action || typeof action !== 'object') return ['the screen declares no action']
  if (typeof action.does !== 'string' || !action.does.trim()) problems.push('the action does not say what it does')
  if (!Array.isArray(action.steps) || action.steps.length === 0) {
    problems.push('the action has no steps')
    return problems
  }
  const check = (steps, where, allowed) => {
    for (const step of steps ?? []) {
      let verb
      try {
        verb = verbOf(step)
      } catch (error) {
        problems.push(`${where}: ${error.message}`)
        continue
      }
      if (!allowed.includes(verb)) problems.push(`${where}: ${verb} is not allowed here`)
      if (verb === 'api' && !/^(GET|POST|PUT|PATCH|DELETE) (\/|\{[a-z_]+\}\/)/.test(step.api)) problems.push(`${where}: api ${JSON.stringify(step.api)} is not "METHOD /path"`)
      if (verb === 'fill' && typeof step.with !== 'string') problems.push(`${where}: fill has no "with"`)
      if (verb === 'select' && typeof step.option !== 'string') problems.push(`${where}: select has no "option"`)
      if (verb === 'read' && typeof step.as !== 'string') problems.push(`${where}: read has no "as"`)
    }
  }
  const browser = verbs.filter((v) => v !== 'api' && v !== 'pkce')
  check(action.setup, 'setup', ['api', 'pkce'])
  check(action.steps, 'steps', browser)
  check(action.cleanup, 'cleanup', ['api'])
  const verbsOfSteps = action.steps.map((s) => { try { return verbOf(s) } catch { return '' } })
  const lastAct = verbsOfSteps.findLastIndex((v) => !assertions.includes(v))
  if (!verbsOfSteps.slice(lastAct + 1).some((v) => assertions.includes(v))) {
    problems.push('the action does not end on an assertion of what the screen shows')
  }
  if (!verbsOfSteps.some((v) => v !== 'goto' && v !== 'read' && !assertions.includes(v))) {
    problems.push('the action only looks: it needs at least one click, fill, select, check or press')
  }
  // Whatever the action names it creates carries the screens- prefix, and comes with a
  // cleanup that removes it.
  const typed = action.steps.filter((s) => s.fill !== undefined && s.creates).map((s) => s.with)
  for (const name of typed) {
    if (!name.startsWith('screens-') && !name.startsWith('SCREENS_') && !name.includes('+screens-')) {
      problems.push(`the action creates ${JSON.stringify(name)}, which does not start with screens-`)
    }
  }
  if (typed.length > 0 && !(action.cleanup?.length > 0) && !action.leaves) {
    problems.push('the action creates an object and has no cleanup')
  }
  return problems
}

// Sets {name_challenge} and {name_state}: a PKCE S256 challenge whose verifier nobody
// needs, since the pass never exchanges the code, and a state.
export function pkce(name, vars) {
  const verifier = randomBytes(32).toString('base64url')
  vars[`${name}_challenge`] = createHash('sha256').update(verifier).digest('base64url')
  vars[`${name}_state`] = randomBytes(16).toString('hex')
}

// Runs one setup or cleanup step. An api step goes through
// call(method, path, body, headers) => { status, text } and saves the values it names
// into vars.
export async function runApi(step, call, vars) {
  if (verbOf(step) === 'pkce') return pkce(step.pkce, vars)
  const [method, rawPath] = step.api.split(' ')
  const path = expand(rawPath, vars)
  const body = step.body === undefined ? undefined : expandAll(step.body, vars)
  for (const [field, flag] of Object.entries(step.sendIf ?? {})) {
    if (typeof vars[flag] !== 'boolean') {
      throw new Error(`{${flag}} has no value; set it in an earlier setup step (it decides whether ${method} ${rawPath} sends ${field}): got ${JSON.stringify(vars[flag])}`)
    }
    if (!vars[flag]) delete body[field]
  }
  const headers = step.headers === undefined ? undefined : expandAll(step.headers, vars)
  const files = step.files === undefined ? undefined : expandAll(step.files, vars)
  const answer = await call(method, path, body, headers, files)
  const want = step.status ?? (method === 'POST' ? [200, 201] : method === 'DELETE' ? [200, 202, 204, 404] : [200])
  if (!want.includes(answer.status)) {
    throw new Error(`${method} ${path} answered ${answer.status}, want ${want.join(' or ')}: ${redact(answer.text).slice(0, 300)}`)
  }
  if (step.save) {
    let json
    try {
      json = JSON.parse(answer.text)
    } catch {
      throw new Error(`${method} ${path} answered no JSON to save from: ${redact(answer.text).slice(0, 200)}`)
    }
    for (const [name, rawSave] of Object.entries(step.save)) {
      const path_ = expand(rawSave, vars)
      const value = pick(json, path_)
      if (value === undefined || value === null || value === '') {
        if (step.orStop) throw new NothingToClean(path_)
        throw new Error(`${method} ${path} has no ${path_} to save as {${name}}`)
      }
      vars[name] = value
    }
  }
}

// Runs one browser step on page. expect is Playwright's; base is the console's origin;
// requested lists the URLs the page asked for so far.
export async function runStep(step, { page, expect, vars, base, requested = [], timeout = 20_000 }) {
  const verb = verbOf(step)
  const at = (spec) => locate(page, spec, vars)
  switch (verb) {
    case 'goto':
      {
        const target = expand(step.goto, vars)
        await page.goto(/^https?:\/\//.test(target) ? target : base + target, { waitUntil: 'domcontentloaded' })
      }
      return
    case 'click':
      await at(step.click).click({ timeout })
      return
    case 'check':
      await at(step.check).check({ timeout })
      return
    case 'fill':
      await at(step.fill).fill(expand(step.with, vars), { timeout })
      return
    case 'select':
      await at(step.select).selectOption({ label: expand(step.option, vars) }, { timeout })
      return
    case 'press':
      await (step.in ? at(step.in) : page.locator('body')).press(step.press, { timeout })
      return
    case 'see':
      await expect(at(step.see), `${JSON.stringify(step.see)} is not visible`).toBeVisible({ timeout: step.timeout ?? timeout })
      return
    case 'gone':
      await expect(at(step.gone), `${JSON.stringify(step.gone)} is still there`).toHaveCount(0, { timeout: step.timeout ?? timeout })
      return
    case 'read': {
      const text = (await at(step.read).textContent({ timeout }))?.trim()
      if (!text) throw new Error(`${JSON.stringify(step.read)} has no text to keep as {${step.as}}`)
      vars[step.as] = text
      return
    }
    case 'requested': {
      const pattern = new RegExp(expand(step.requested, vars))
      await expect.poll(() => requested.some((u) => pattern.test(u)), { message: `the page never asked for ${pattern}`, timeout: step.timeout ?? timeout }).toBe(true)
      // A request to a closed port ends on the browser's error page; the next step starts
      // once it has.
      await page.waitForLoadState('load').catch(() => {})
      return
    }
    case 'url':
      await expect(page).toHaveURL(new RegExp(expand(step.url, vars)), { timeout: step.timeout ?? timeout })
      return
    default:
      throw new Error(`${verb} is an api step; it runs in setup or cleanup`)
  }
}

// Runs setup, opens the screen (open, given by the caller, once setup has saved the values
// the screen's path names), runs the steps and then the cleanup, which runs even when a
// step failed. A cleanup failure is reported after the step's failure, never instead of it.
// Before the cleanup, a failed step goes to failed(error), while the screen still shows
// what went wrong, and then leave() takes the page off the screen, so a request the screen
// still has in flight does not meet the object the cleanup deletes.
export async function runAction(action, { page, expect, vars, base, call, timeout, open, requested, failed, leave }) {
  let failure
  try {
    for (const step of action.setup ?? []) await runApi(step, call, vars)
    if (open) await open()
    for (const step of action.steps) await runStep(step, { page, expect, vars, base, requested, timeout })
  } catch (error) {
    failure = error
    if (failed) await failed(error)
  }
  if (leave) await leave()
  const leftovers = []
  for (const step of action.cleanup ?? []) {
    try {
      await runApi(step, call, vars)
    } catch (error) {
      if (error instanceof NothingToClean) break
      leftovers.push(error.message)
    }
  }
  if (failure && leftovers.length) failure.message += `\ncleanup also failed: ${leftovers.join('; ')}`
  if (failure) throw failure
  if (leftovers.length) throw new Error(`the action passed but its cleanup failed: ${leftovers.join('; ')}`)
}

// namesThatMeet(pillars): where two pillars, which run side by side (screens.spec.mjs), make
// names in one list such that one contains the other. A screen finds what it made by name, and
// a role name matches any name that contains it, so a screen looking for "screens-{run}" would
// also find another pillar's "screens-{run}-settings" and act on an object that is not its own.
// A list is named by the DELETE of a cleanup. A screen makes a name in it by typing it in a
// field marked creates, or by a setup POST to the list, such as POST /v1/api-keys for
// DELETE /v1/api-keys/{id}.
export function namesThatMeet(pillars) {
  const named = /screens-\{(?:run|RUN)(?::\d+)?\}[\w{}.:-]*/g
  const names = (text) => String(text).match(named) ?? []
  const made = []
  for (const pillar of pillars) {
    for (const screen of pillar.screens) {
      const action = screen.action
      const lists = (action.cleanup ?? [])
        .filter((step) => typeof step.api === 'string' && step.api.startsWith('DELETE '))
        .map((step) => step.api.slice('DELETE '.length).replace(/\{[^}]+\}/g, '{}'))
      const typed = action.steps.filter((step) => step.creates).flatMap((step) => names(step.with))
      for (const list of new Set(lists)) {
        const posted = (action.setup ?? [])
          .filter((step) => step.api === `POST ${list.replace(/\/\{\}$/, '')}`)
          .flatMap((step) => names(JSON.stringify(step.body ?? {})))
        for (const name of new Set([...typed, ...posted])) made.push({ pillar: pillar.id, screen: `${pillar.id}/${screen.name}`, list, name })
      }
    }
  }
  const meetings = []
  for (const a of made) {
    for (const b of made) {
      if (a.pillar !== b.pillar && a.list === b.list && b.name.includes(a.name)) {
        meetings.push(`${a.screen} looks for "${a.name}" in ${a.list}, where ${b.screen} makes "${b.name}"`)
      }
    }
  }
  return meetings
}
