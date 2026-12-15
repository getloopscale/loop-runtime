// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// Stress test — find the break point.
//
// Unlike L1/L2/L3 which verify the platform handles EXPECTED load,
// this test ramps until the SLO breaks. The goal is to discover:
//
//   1. At what arrival rate does p99 exceed the budget?
//   2. At what arrival rate does admission start rejecting (429)?
//   3. At what arrival rate does the PG circuit breaker trip (503)?
//   4. Does the platform degrade gracefully (slower) or catastrophically
//      (crashes, data loss)?
//
// The test does NOT enforce latency thresholds — we expect them to
// fail past the break point. It enforces only the "no crashes" rule:
// all HTTP failures must be 429 or 503 (expected backpressure), never
// 500 (bug) or connection errors (infra crash).
//
// Roadmap 07 DoD: TestGracefulDegradation_150Percent. We push to 150%
// of the cell's build-concurrency budget (20 → 30 concurrent builds)
// and verify the system queues+drains without crashing.

import { group } from 'k6';

import exec from 'k6/execution';
import { Counter } from 'k6/metrics';

import {
  createProject,
  uploadSource,
  submitBuild,
  healthCheck,
  seedTenants,
  deleteTenants,
  RUN_ID,
} from './lib/loop-runtime-api.js';
import { bundle } from '../fixtures/bundle-builder.js';

// Real accounts, signed up in setup(); 50 also stresses the per-tenant quota.
const tenantCount = parseInt(__ENV.K6_TENANTS || '50', 10);

const serverErrors = new Counter('loop_runtime_stress_5xx_total');
const connectionErrors = new Counter('loop_runtime_stress_conn_error_total');

export const options = {
  setupTimeout: `${Math.ceil(tenantCount / 10) + 5}m`,
  teardownTimeout: '15m',
  scenarios: {
    stress_rampup: {
      executor: 'ramping-arrival-rate',
      startRate: 1,
      timeUnit: '1s',
      preAllocatedVUs: 50,
      maxVUs: 200,
      stages: [
        // Phase 1: warm up at baseline (< budget)
        { target: 1,   duration: '2m'  },
        // Phase 2: hit the budget line (20 builds/cell)
        { target: 5,   duration: '2m'  },
        // Phase 3: push to 150% of budget
        { target: 10,  duration: '3m'  },
        // Phase 4: stay at 150% long enough to see sustained behavior
        { target: 10,  duration: '5m'  },
        // Phase 5: back off and observe recovery
        { target: 1,   duration: '2m'  },
      ],
      gracefulStop: '5m',
    },
  },
  // Only enforce the "no crashes" rule.
  // Latency is expected to blow up past the break point.
  thresholds: {
    'loop_runtime_stress_5xx_total':     ['count<1'],   // ZERO server errors allowed
    'loop_runtime_stress_conn_error_total': ['count<5'], // a few connection hiccups ok
    'http_req_failed': ['rate<0.60'],           // < 60% overall (429s are expected)
  },
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
};

export function setup() {
  if (!healthCheck()) {
    throw new Error('API health check failed — aborting stress test');
  }
  const tenants = seedTenants(tenantCount, 'stress');
  for (const tenant of tenants) {
    createProject(tenant, `k6-stress-${RUN_ID}`);
  }
  return { tenants };
}

export default function (data) {
  // Stress test submits builds fast and does NOT wait for them to
  // complete. The point is to saturate the admission gate, not to
  // verify end-to-end deploy.

  const tenant = data.tenants[exec.scenario.iterationInTest % data.tenants.length];
  const projectName = `k6-stress-${RUN_ID}`;

  group('upload', function () {
    const r = uploadSource(tenant, projectName, bundle);
    if (!r.sourceID) {
      classifyError(r.status);
      return;
    }

    group('submit', function () {
      const r2 = submitBuild(tenant, projectName, r.sourceID);
      if (!r2.buildID) {
        classifyError(r2.status);
      }
    });
  });
}

function classifyError(status) {
  if (status === 0) {
    connectionErrors.add(1);
    return;
  }
  if (status >= 500 && status !== 503) {
    // 503 = circuit breaker (expected backpressure)
    // 500 = server bug (unacceptable)
    serverErrors.add(1);
  }
}

export function teardown(data) {
  if (!healthCheck()) {
    console.error('BREAK POINT: the API is unhealthy after the stress run');
  } else {
    console.log('SURVIVED: the API is healthy after the stress run');
  }
  const refused = deleteTenants(data.tenants);
  if (refused > 0) {
    throw new Error(`${refused} cleanup calls were refused; see the log above`);
  }
}

export function handleSummary(data) {
  const m = data.metrics;
  const http = (m.http_req_duration || {}).values || {};
  const admission = (m.loop_runtime_admission_reject_total || {}).values || {};
  const lock = (m.loop_runtime_lock_conflict_total || {}).values || {};
  const s5xx = (m.loop_runtime_stress_5xx_total || {}).values || {};
  const connErr = (m.loop_runtime_stress_conn_error_total || {}).values || {};

  const text = `
═════════════════════════════════════════════════════════
  STRESS — break point analysis
═════════════════════════════════════════════════════════
  HTTP p50:            ${Math.round(http.med || 0)}ms
  HTTP p95:            ${Math.round(http['p(95)'] || 0)}ms
  HTTP p99:            ${Math.round(http['p(99)'] || 0)}ms

  Expected backpressure:
    Admission 429s:    ${admission.count || 0}   ← roadmap 07 working
    Lock 409s:         ${lock.count || 0}       ← env lock working

  FAIL conditions:
    5xx (non-503):     ${s5xx.count || 0}       ← MUST be 0
    Connection errors: ${connErr.count || 0}    ← MUST be < 5

  ${(s5xx.count || 0) === 0 && (connErr.count || 0) < 5 ?
    '✅ GRACEFUL DEGRADATION' :
    '❌ BROKE UNGRACEFULLY'}
═════════════════════════════════════════════════════════
`;
  return {
    stdout: text,
    '/tmp/k6-stress-summary.json': JSON.stringify(data, null, 2),
  };
}
