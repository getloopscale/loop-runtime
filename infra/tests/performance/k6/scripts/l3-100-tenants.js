// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// L3: 100 tenants, ramping to 3 deploys a minute held for 55 minutes, about
// two deploys per tenant over the run.
//
// Seeding: every tenant is a real signup, and loop-console exchanges at most 10
// sessions a minute per client address, so setup() takes about K6_TENANTS / 10
// minutes.

import exec from 'k6/execution';

import { deployApp, seedTenants, deleteTenants, healthCheck, RUN_ID } from './lib/loop-runtime-api.js';
import { thresholdsFor } from './lib/thresholds.js';
import { bundle } from '../fixtures/bundle-builder.js';

const tenantCount = parseInt(__ENV.K6_TENANTS || '100', 10);
export const options = {
  setupTimeout: `${Math.ceil(tenantCount / 10) + 5}m`,
  teardownTimeout: '20m',
  scenarios: {
    l3_sustained: {
      executor: 'ramping-arrival-rate',
      startRate: 1,
      timeUnit: '1m',
      preAllocatedVUs: 40,
      maxVUs: 200,
      stages: [
        { target: 1, duration: '3m'  },  // warm up
        { target: 3, duration: '5m'  },  // ramp
        { target: 3, duration: '55m' },  // sustained
        { target: 0, duration: '5m'  },  // drain
      ],
      gracefulStop: '30m',
    },
  },
  thresholds: thresholdsFor('l3'),
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
};

export function setup() {
  if (!healthCheck()) {
    throw new Error('API health check failed, aborting L3');
  }
  return { tenants: seedTenants(tenantCount, 'l3') };
}

// Each iteration is one push by one tenant; iterations cycle over the tenants,
// and each tenant keeps one project it deploys again and again.
export default function (data) {
  const tenant = data.tenants[exec.scenario.iterationInTest % data.tenants.length];
  deployApp(tenant, `k6-l3-${RUN_ID}`, bundle);
}

export function teardown(data) {
  const refused = deleteTenants(data.tenants);
  if (refused > 0) {
    throw new Error(`${refused} cleanup calls were refused; see the log above`);
  }
}
