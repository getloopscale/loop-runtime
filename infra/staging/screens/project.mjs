// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// The validation project the {project} screens open. app-lifecycle step 8 deletes it, and
// whether a later journey recreated it used to depend on the suite's random order (#426),
// so the pass makes sure it exists before the first screen.
//
// request(method, path, body) calls the console with the validation identity's session and
// resolves to { status, text }. Returns 'exists' or 'created'; any other answer throws, so a
// pass that cannot set up its project fails on that and not on the screens after it.
export async function ensureProject(request, project) {
  const path = `/engine/api/v1/projects/${encodeURIComponent(project)}`
  const found = await request('GET', path)
  if (found.status === 200) return 'exists'
  if (found.status !== 404) {
    throw new Error(`GET ${path} answered ${found.status}: ${found.text.slice(0, 300)}`)
  }
  const created = await request('POST', '/engine/api/v1/projects', { name: project })
  if (created.status !== 201 && created.status !== 200) {
    throw new Error(`POST /engine/api/v1/projects answered ${created.status}: ${created.text.slice(0, 300)}`)
  }
  return 'created'
}
