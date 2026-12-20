// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// L2: the nominal load of decision B5, read from thresholds.js: 50 tenants,
// each pushing every 10 minutes, so 5 pushes a minute held for 25 minutes.
//
// Seeding: every tenant is a real signup, and loop-console exchanges at most 10
// sessions a minute per client address, so setup() takes about K6_TENANTS / 10
// minutes.

import exec from 'k6/execution';

import { deployApp, seedTenants, deleteTenants, healthCheck, RUN_ID } from './lib/loop-runtime-api.js';
import { thresholdsFor, nominalLoad } from './lib/thresholds.js';
import { bundle } from '../fixtures/bundle-builder.js';

const tenantCount = parseInt(__ENV.K6_TENANTS || String(nominalLoad.tenants), 10);
const pushesPerMinute = tenantCount / nominalLoad.pushIntervalMinutes;

export const options = {
  setupTimeout: `${Math.ceil(tenantCount / 10) + 5}m`,
  teardownTimeout: '15m',
  scenarios: {
    l2_sustained: {
      executor: 'ramping-arrival-rate',
      startRate: 1,
      timeUnit: '1m',
      // An iteration lives about 6 minutes (build, deploy, verify), so the
      // steady state holds about 30 in flight; 80 leaves room for a slow phase.
      preAllocatedVUs: 30,
      maxVUs: 80,
      stages: [
        { target: pushesPerMinute, duration: '5m'  }, // ramp up
        { target: pushesPerMinute, duration: '25m' }, // nominal load
        { target: 0,               duration: '2m'  }, // drain
      ],
      gracefulStop: '30m',
    },
  },
  thresholds: thresholdsFor('l2'),
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
};

export function setup() {
  if (!healthCheck()) {
    throw new Error('API health check failed, aborting L2');
  }
  return { tenants: seedTenants(tenantCount, 'l2') };
}

// Each iteration is one push by one tenant; iterations cycle over the tenants,
// and each tenant keeps one project it deploys again and again.
export default function (data) {
  const tenant = data.tenants[exec.scenario.iterationInTest % data.tenants.length];
  deployApp(tenant, `k6-l2-${RUN_ID}`, bundle);
}

export function teardown(data) {
  const refused = deleteTenants(data.tenants);
  if (refused > 0) {
    throw new Error(`${refused} cleanup calls were refused; see the log above`);
  }
}
