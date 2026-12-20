// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// L4: 500 tenants on one cell, ramping to 10 deploys a minute held for 90
// minutes. It exercises admission control, the database pool under 500 tenants
// polling, and Argo CD at 500 apps.
//
// Seeding: every tenant is a real signup, and loop-console exchanges at most 10
// sessions a minute per client address, so setup() takes about K6_TENANTS / 10
// minutes.

import exec from 'k6/execution';

import { deployApp, seedTenants, deleteTenants, healthCheck, RUN_ID } from './lib/loop-runtime-api.js';
import { thresholdsFor } from './lib/thresholds.js';
import { bundle } from '../fixtures/bundle-builder.js';

const tenantCount = parseInt(__ENV.K6_TENANTS || '500', 10);
export const options = {
  setupTimeout: `${Math.ceil(tenantCount / 10) + 5}m`,
  teardownTimeout: '60m',
  scenarios: {
    l4_sustained: {
      executor: 'ramping-arrival-rate',
      startRate: 1,
      timeUnit: '1m',
      preAllocatedVUs: 100,
      maxVUs: 600,
      stages: [
        { target: 2,   duration: '5m'  },  // warm up
        { target: 5,   duration: '10m' },  // ramp
        { target: 10,  duration: '90m' },  // sustained
        { target: 5,   duration: '10m' },  // cool down
        { target: 0,   duration: '5m'  },  // drain
      ],
      gracefulStop: '30m',
    },
  },
  thresholds: Object.assign(thresholdsFor('l4'), {
    // Origin: no recorded decision (guard). Admission rejects under 5% of
    // about 500 submissions.
    'loop_runtime_admission_reject_total': ['count<25'],
  }),
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
};

export function setup() {
  if (!healthCheck()) {
    throw new Error('API health check failed, aborting L4');
  }
  return { tenants: seedTenants(tenantCount, 'l4') };
}

// Each iteration is one push by one tenant; iterations cycle over the tenants,
// and each tenant keeps one project it deploys again and again.
export default function (data) {
  const tenant = data.tenants[exec.scenario.iterationInTest % data.tenants.length];
  deployApp(tenant, `k6-l4-${RUN_ID}`, bundle);
}

export function teardown(data) {
  const refused = deleteTenants(data.tenants);
  if (refused > 0) {
    throw new Error(`${refused} cleanup calls were refused; see the log above`);
  }
}
