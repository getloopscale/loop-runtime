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
  // SCREENS_WORKERS browsers, one pillar each at a time (screens.spec.mjs). Each worker paces
  // its calls to its share of the identity's budget (#416). The pass runs on the zone host's
  // Docker, so its browsers take no CPU from the host that runs the platform.
  workers: Number(process.env.SCREENS_WORKERS || 1),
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
