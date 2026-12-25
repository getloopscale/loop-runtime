// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

import { randomUUID } from 'node:crypto'

// The calls the pass makes with the validation identity's session, as the screens' own calls
// do: the actions' setup and cleanup, and the pass's project (global-setup.mjs). api() is the
// Playwright request context, made with the session cookie; origin is the console's.
// onEngineCall runs for each /engine call, for the pacing of screens.spec.mjs. A path is the
// console's, or a full URL of another host. files, when given, make the call a multipart form
// with body as its plain fields.
export function engineCall(api, origin, onEngineCall = () => {}) {
  return async (method, path, body, headers = {}, files) => {
    if (path.startsWith('/engine/')) onEngineCall()
    // An unsafe method with a session cookie must come from the console's own origin.
    const unsafe = method === 'GET' ? {} : { 'Idempotency-Key': randomUUID(), Origin: origin }
    const options = { method, headers: { ...unsafe, ...headers } }
    if (files) {
      const form = new FormData()
      for (const [name, value] of Object.entries(body ?? {})) form.append(name, value)
      for (const f of files) form.append(f.field, new Blob([f.content], { type: f.type }), f.name)
      options.multipart = form
    } else {
      options.data = body
    }
    const response = await api().fetch(path, options)
    return { status: response.status(), text: await response.text() }
  }
}
