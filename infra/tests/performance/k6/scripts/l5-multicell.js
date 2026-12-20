// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// L5: 5,000 tenants across the cells the placement engine spreads them over,
// ramping to 20 deploys a minute held for 3 hours. At this size the seeding
// alone takes over 8 hours at the session exchange limit; a run needs that
// limit raised for the load generator's address first.
//
// Seeding: every tenant is a real signup, and loop-console exchanges at most 10
// sessions a minute per client address, so setup() takes about K6_TENANTS / 10
// minutes.

import exec from 'k6/execution';

import { deployApp, seedTenants, deleteTenants, healthCheck, RUN_ID } from './lib/loop-runtime-api.js';
import { thresholdsFor } from './lib/thresholds.js';
import { bundle } from '../fixtures/bundle-builder.js';

const tenantCount = parseInt(__ENV.K6_TENANTS || '5000', 10);
export const options = {
  setupTimeout: `${Math.ceil(tenantCount / 10) + 5}m`,
  teardownTimeout: '240m',
  scenarios: {
    l5_multicell: {
      executor: 'ramping-arrival-rate',
      startRate: 1,
      timeUnit: '1m',
      preAllocatedVUs: 200,
      maxVUs: 1000,
      stages: [
        { target: 5,   duration: '10m' },  // warm up
        { target: 20,  duration: '20m' },  // ramp
        { target: 20,  duration: '180m' }, // sustained
        { target: 10,  duration: '20m' },  // cool down
        { target: 0,   duration: '10m' },  // drain
      ],
      gracefulStop: '30m',
    },
  },
  thresholds: Object.assign(thresholdsFor('l5'), {
    // Origin: no recorded decision (guard).
    'loop_runtime_admission_reject_total': ['count<50'],
  }),
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
};

export function setup() {
  if (!healthCheck()) {
    throw new Error('API health check failed, aborting L5');
  }
  return { tenants: seedTenants(tenantCount, 'l5') };
}

// Each iteration is one push by one tenant; iterations cycle over the tenants,
// and each tenant keeps one project it deploys again and again.
export default function (data) {
  const tenant = data.tenants[exec.scenario.iterationInTest % data.tenants.length];
  deployApp(tenant, `k6-l5-${RUN_ID}`, bundle);
}

export function teardown(data) {
  const refused = deleteTenants(data.tenants);
  if (refused > 0) {
    throw new Error(`${refused} cleanup calls were refused; see the log above`);
  }
}
