// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// The screen pass of a validation (infra/validate/validate.sh, run_screens). It runs
// in the Playwright image whose version matches package.json, against the public console.
import { defineConfig } from '@playwright/test'

export default defineConfig({
  testDir: '.',
  testMatch: 'screens.spec.mjs',
  // The pass's project and the values every worker shares, set up once for the whole pass:
  // Playwright starts a new worker after a failed screen, and the screens after it run there
  // against the same project (#1058).
  globalSetup: './global-setup.mjs',
  // One browser: one worker keeps the pacing in screens.spec.mjs in a single process
  // (#416), and spares the host, where a load above 10 turns screens into 502s.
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
