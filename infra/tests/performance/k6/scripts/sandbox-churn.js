// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// Sandbox create churn: sandboxes created, used once and deleted at a steady
// rate, through loop-console's /v1/sandboxes with the tenant's token, the way
// the loopsandbox SDK calls it.
//
// Each iteration creates a sandbox, runs one command in it and deletes it. The
// create names python:3.12-slim only where GET /v1/capabilities says the deployment
// runs images: the firecracker driver boots its own root filesystem and answers 400
// to an image. The measures are how long a create takes to reach running, how
// often it does, and whether the deletes keep up (no sandbox left behind).
//
// Settings:
//   K6_TENANTS        accounts the iterations rotate over (default 3)
//   K6_SANDBOX_RATE   creates a minute (default 6)
//   K6_DURATION       how long the rate is held (default 10m)

import exec from 'k6/execution';
import { Rate, Trend, Counter } from 'k6/metrics';

import { app, seedTenants, deleteTenants, healthCheck, RUN_ID } from './lib/loop-runtime-api.js';

const tenantCount = parseInt(__ENV.K6_TENANTS || '3', 10);
const ratePerMinute = parseInt(__ENV.K6_SANDBOX_RATE || '6', 10);

const sandboxCreated = new Rate('loop_runtime_sandbox_created');
const sandboxCreateDuration = new Trend('loop_runtime_sandbox_create_duration_ms', true);
const sandboxExecuted = new Rate('loop_runtime_sandbox_executed');
const sandboxDeleted = new Rate('loop_runtime_sandbox_deleted');
const sandboxLeftBehind = new Counter('loop_runtime_sandbox_left_behind_total');

export const options = {
  setupTimeout: '10m',
  teardownTimeout: '10m',
  scenarios: {
    sandbox_churn: {
      executor: 'constant-arrival-rate',
      rate: ratePerMinute,
      timeUnit: '1m',
      duration: __ENV.K6_DURATION || '10m',
      preAllocatedVUs: 4,
      maxVUs: 20,
      gracefulStop: '3m',
    },
  },
  thresholds: {
    // Origin: no recorded decision (guards for this scenario).
    loop_runtime_sandbox_created: ['rate>=0.99'],
    loop_runtime_sandbox_create_duration_ms: ['p(95)<30000'],
    loop_runtime_sandbox_executed: ['rate>=0.99'],
    loop_runtime_sandbox_deleted: ['rate>=0.99'],
    loop_runtime_sandbox_left_behind_total: ['count<1'],
    // Origin: the Sloth SLO api-availability, as in thresholds.js.
    loop_runtime_api_server_error: ['rate<=0.001'],
  },
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
};

export function setup() {
  if (!healthCheck()) {
    throw new Error('API health check failed, aborting sandbox-churn');
  }
  const tenants = seedTenants(tenantCount, 'sandbox');
  const caps = app(tenants[0], 'GET', '/v1/capabilities', null, { endpoint: 'sandbox_capabilities' });
  const images = caps.body && caps.body.images ? caps.body.images.supported : undefined;
  if (caps.status !== 200 || typeof images !== 'boolean') {
    deleteTenants(tenants);
    throw new Error(`GET /v1/capabilities has no images.supported: HTTP ${caps.status} ${JSON.stringify(caps.body)}`);
  }
  return { tenants, images };
}

export default function (data) {
  const tenant = data.tenants[exec.scenario.iterationInTest % data.tenants.length];

  const start = Date.now();
  const create = Object.assign(
    data.images ? { image: 'python:3.12-slim' } : {},
    { ttl_seconds: 600, metadata: { k6_run: RUN_ID } },
  );
  const created = app(tenant, 'POST', '/v1/sandboxes', create, { endpoint: 'sandbox_create', timeout: '120s' });
  const sandbox = created.body || {};
  const ok = created.status === 201 && sandbox.state === 'running' && !!sandbox.id;
  sandboxCreated.add(ok ? 1 : 0);
  if (!sandbox.id) {
    console.error(`sandbox create for ${tenant.id}: HTTP ${created.status} ${JSON.stringify(created.body)}`);
    return;
  }
  sandboxCreateDuration.add(Date.now() - start);

  const ran = app(tenant, 'POST', `/v1/sandboxes/${sandbox.id}/executions`, {
    cmd: ['python3', '-c', 'print(6 * 7)'],
    timeout_ms: 60000,
  }, { endpoint: 'sandbox_exec', timeout: '90s' });
  sandboxExecuted.add(ran.status === 200 && ran.body && ran.body.exit_code === 0 ? 1 : 0);

  const deleted = app(tenant, 'DELETE', `/v1/sandboxes/${sandbox.id}`, null, { endpoint: 'sandbox_delete', expectAny: true });
  const gone = deleted.status === 204 || deleted.status === 200 || deleted.status === 404;
  sandboxDeleted.add(gone ? 1 : 0);
  if (!gone) {
    console.error(`sandbox delete ${sandbox.id}: HTTP ${deleted.status}`);
  }
}

// Counts and deletes every sandbox this run left, then deletes the accounts.
export function teardown(data) {
  let refused = 0;
  for (const tenant of data.tenants) {
    const listed = app(tenant, 'GET', '/v1/sandboxes', null, { endpoint: 'sandbox_list', expectAny: true });
    for (const sandbox of (listed.body && listed.body.sandboxes) || []) {
      sandboxLeftBehind.add(1);
      const deleted = app(tenant, 'DELETE', `/v1/sandboxes/${sandbox.id}`, null, { endpoint: 'sandbox_delete', expectAny: true });
      if (deleted.status !== 204 && deleted.status !== 200 && deleted.status !== 404) {
        refused++;
      }
    }
  }
  refused += deleteTenants(data.tenants);
  if (refused > 0) {
    throw new Error(`${refused} cleanup calls were refused; see the log above`);
  }
}
