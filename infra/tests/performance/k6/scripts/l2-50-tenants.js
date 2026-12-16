// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// L2 — 50 tenants sustained load.
//
// Scenario differs from L1: we use the ARRIVAL-RATE executor instead
// of per-vu-iterations. This is important because:
//
//   - per-vu-iterations schedules work based on response time (a slow
//     build holds its VU and blocks the next one — coordinated omission).
//   - constant-arrival-rate fires a fixed number of iterations per unit
//     time REGARDLESS of how long they take. This is the only way to
//     measure what the platform does at sustained N tenant/min.
//
// Target: the nominal load of thresholds.js (decision B5): 50 tenants, each
// pushing every 10 minutes, so 5 pushes a minute held for 25 minutes. Each
// iteration is one push by tenant (iteration mod 50).
//
// Thresholds: the base targets of thresholds.js.

import { group, sleep } from 'k6';
import exec from 'k6/execution';

import {
  createProject,
  uploadSource,
  submitBuild,
  pollBuildUntilDone,
  healthCheck,
  verifyAppLive,
  appURL,
} from './lib/loop-runtime-api.js';
import { thresholdsFor, nominalLoad } from './lib/thresholds.js';
import { loadBundleBytes } from '../fixtures/bundle-builder.js';

const pushesPerMinute = nominalLoad.tenants / nominalLoad.pushIntervalMinutes;

export const options = {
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
      gracefulStop: '30m', // let in-flight builds finish
    },
  },
  thresholds: thresholdsFor('l2'),
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
};

export function setup() {
  if (!healthCheck()) {
    throw new Error('API health check failed — aborting L2 test');
  }
  return { bundle: loadBundleBytes() };
}

export default function (data) {
  // The nominal load is a fixed set of tenants pushing again and again, so
  // iterations cycle over them.
  const iterID = exec.scenario.iterationInTest;
  const tenantN = iterID % nominalLoad.tenants;
  const tenantID = `k6-l2-tn-${tenantN}`;
  const userID = `k6-l2-user-${tenantN}`;
  const email = `k6-l2-${tenantN}@loop-runtime.test`;
  const projectName = `k6-l2-app-${tenantN}`;

  let commitSHA, buildID;

  group('create project', function () {
    const r = createProject(tenantID, projectName, userID, email);
    if (!r.ok && r.status !== 402) {
      return;
    }
  });

  // Shorter reconcile wait at L2 — TenantController is warm.
  sleep(10);

  group('upload source', function () {
    const r = uploadSource(tenantID, projectName, data.bundle, userID, email);
    if (r.ok) commitSHA = r.commitSHA;
  });
  if (!commitSHA) return;

  group('submit build', function () {
    const idempKey = `k6-l2-${iterID}-${Date.now()}`;
    const r = submitBuild(tenantID, projectName, commitSHA, idempKey, userID, email);
    if (r.ok) buildID = r.buildID;
  });
  if (!buildID) return;

  let buildOK = false;
  group('poll until done', function () {
    const r = pollBuildUntilDone(tenantID, buildID, userID, email, 15 * 60 * 1000, 20 * 1000);
    buildOK = r.ok;
  });

  if (!buildOK) return;

  group('verify app live', function () {
    const url = appURL(tenantID, projectName);
    verifyAppLive(url, 120 * 1000);
  });
}

export function teardown() {
  healthCheck();
}

export function handleSummary(data) {
  return {
    stdout: buildReport('L2 — 50 tenants sustained', data),
    '/tmp/k6-l2-summary.json': JSON.stringify(data, null, 2),
  };
}

function buildReport(title, data) {
  const m = data.metrics;
  const succeeded = (m.loop_runtime_build_succeeded || {}).values || {};
  const verified = (m.loop_runtime_app_verified || {}).values || {};
  const deploy = (m.loop_runtime_deploy_duration_ms || {}).values || {};
  const verify = (m.loop_runtime_app_verify_duration_ms || {}).values || {};
  const admissionRej = (m.loop_runtime_admission_reject_total || {}).values || {};
  return `
═════════════════════════════════════════════════════════
  ${title}
═════════════════════════════════════════════════════════
  Build success rate:  ${(succeeded.rate * 100 || 0).toFixed(2)}%
  Apps verified live:  ${(verified.rate * 100 || 0).toFixed(2)}%
  Total builds:        ${succeeded.count || 0}
  Deploy p50:          ${Math.round((deploy.med || 0) / 1000)}s
  Deploy p95:          ${Math.round((deploy['p(95)'] || 0) / 1000)}s
  Deploy p99:          ${Math.round((deploy['p(99)'] || 0) / 1000)}s
  App verify p95:      ${Math.round((verify['p(95)'] || 0) / 1000)}s
  Admission rejects:   ${admissionRej.count || 0}
═════════════════════════════════════════════════════════
`;
}
