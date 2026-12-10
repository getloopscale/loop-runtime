// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// The screen pass of the staging validate (infra/staging/validate.sh, run_screens). It runs
// in the Playwright image whose version matches package.json, against the public console.
import { defineConfig } from '@playwright/test'

export default defineConfig({
  testDir: '.',
  testMatch: 'screens.spec.mjs',
  // One browser: the pass is one identity from one address, and the API limits each address
  // before authentication (#416). One worker also keeps the pacing in screens.spec.mjs in a
  // single process, and spares the host, where a load above 10 turns screens into 502s.
  workers: 1,
  // A screen that fails once is a failure: the pass reports what the console did.
  retries: 0,
  timeout: 90_000,
  reporter: [['list'], ['json', { outputFile: process.env.SCREENS_REPORT_FILE || 'screens-report.json' }]],
  use: {
    viewport: { width: 1440, height: 1000 },
    ignoreHTTPSErrors: false,
    trace: 'off',
  },
})
