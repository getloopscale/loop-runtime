// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// L1: the smoke level. K6_TENANTS accounts (10 by default) sign up for real,
// each deploys one app the way the CLI does, and every account is deleted at
// the end.
//
// Each VU owns one tenant and deploys once, so the run measures a burst of
// K6_TENANTS concurrent deploys. A short run on a small environment sets
// K6_TENANTS=2.

import exec from 'k6/execution';

import { deployApp, seedTenants, deleteTenants, healthCheck, RUN_ID } from './lib/loop-runtime-api.js';
import { thresholdsFor } from './lib/thresholds.js';
import { bundle } from '../fixtures/bundle-builder.js';

const tenantCount = parseInt(__ENV.K6_TENANTS || '10', 10);

export const options = {
  setupTimeout: '10m',
  teardownTimeout: '10m',
  scenarios: {
    l1_smoke: {
      executor: 'per-vu-iterations',
      vus: tenantCount,
      iterations: 1,
      maxDuration: '25m',
      gracefulStop: '2m',
    },
  },
  thresholds: thresholdsFor('l1'),
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
};

export function setup() {
  if (!healthCheck()) {
    throw new Error('API health check failed, aborting L1');
  }
  return { tenants: seedTenants(tenantCount, 'l1') };
}

export default function (data) {
  const tenant = data.tenants[exec.vu.idInTest - 1];
  deployApp(tenant, `k6-l1-${RUN_ID}`, bundle);
}

export function teardown(data) {
  const refused = deleteTenants(data.tenants);
  if (refused > 0) {
    throw new Error(`${refused} cleanup calls were refused; see the log above`);
  }
}
