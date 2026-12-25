// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// RAG ingest: documents sent to a collection at a steady rate through
// loop-console's /v1/rag with an API key, the way a customer's app calls it,
// each one followed until it is ready to search.
//
// Every document is embedded by the platform's real provider, so the default
// rate is low on purpose: each iteration costs a few embedding calls.
//
// Settings:
//   K6_TENANTS     accounts the iterations rotate over (default 2)
//   K6_RAG_RATE    documents a minute (default 4)
//   K6_DURATION    how long the rate is held (default 10m)

import exec from 'k6/execution';
import { sleep } from 'k6';
import { Rate, Trend } from 'k6/metrics';

import { app, seedTenants, deleteTenants, mintApiKey, revokeApiKey, healthCheck, RUN_ID } from './lib/loop-runtime-api.js';

const tenantCount = parseInt(__ENV.K6_TENANTS || '2', 10);
const ratePerMinute = parseInt(__ENV.K6_RAG_RATE || '4', 10);

const documentAccepted = new Rate('loop_runtime_rag_document_accepted');
const documentReady = new Rate('loop_runtime_rag_document_ready');
const ingestDuration = new Trend('loop_runtime_rag_ingest_duration_ms', true);

export const options = {
  setupTimeout: '10m',
  teardownTimeout: '10m',
  scenarios: {
    rag_ingest: {
      executor: 'constant-arrival-rate',
      rate: ratePerMinute,
      timeUnit: '1m',
      duration: __ENV.K6_DURATION || '10m',
      preAllocatedVUs: 4,
      maxVUs: 20,
      gracefulStop: '5m',
    },
  },
  thresholds: {
    // Origin: no recorded decision (guards for this scenario).
    loop_runtime_rag_document_accepted: ['rate>=0.99'],
    loop_runtime_rag_document_ready: ['rate>=0.99'],
    loop_runtime_rag_ingest_duration_ms: ['p(95)<120000'],
    // Origin: the Sloth SLO api-availability, as in thresholds.js.
    loop_runtime_api_server_error: ['rate<=0.001'],
  },
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
};

// A few paragraphs, so each document is split into more than one chunk.
const paragraph = 'LoopScale runs agentic apps. A project holds environments, each with its own releases, secrets and domains. ';

export function setup() {
  if (!healthCheck()) {
    throw new Error('API health check failed, aborting rag-ingest');
  }
  const tenants = seedTenants(tenantCount, 'rag');
  const workspaces = [];
  for (const tenant of tenants) {
    const key = mintApiKey(tenant, `k6-rag-${RUN_ID}`, ['rag:read', 'rag:write', 'rag:delete']);
    if (!key) {
      deleteTenants(tenants);
      throw new Error(`could not mint an API key for ${tenant.id}`);
    }
    const collection = app(tenant, 'POST', '/v1/rag/collections', { name: `k6-rag-${RUN_ID}` }, { key: key.secret, endpoint: 'rag_collection_create' });
    if (collection.status !== 201 || !collection.body || !collection.body.id) {
      revokeApiKey(tenant, key.id);
      deleteTenants(tenants);
      throw new Error(`creating a collection for ${tenant.id}: HTTP ${collection.status}`);
    }
    workspaces.push({ tenant, key, collectionID: collection.body.id });
  }
  return { workspaces };
}

export default function (data) {
  const { tenant, key, collectionID } = data.workspaces[exec.scenario.iterationInTest % data.workspaces.length];
  const start = Date.now();

  const sent = app(tenant, 'POST', '/v1/rag/documents/raw', {
    collection_id: collectionID,
    name: `k6-${RUN_ID}-${exec.scenario.iterationInTest}.md`,
    content: paragraph.repeat(40),
  }, { key: key.secret, endpoint: 'rag_document_create' });
  const documentID = sent.body && sent.body.id;
  const accepted = [200, 201, 202].includes(sent.status) && !!documentID;
  documentAccepted.add(accepted ? 1 : 0);
  if (!accepted) {
    console.error(`document for ${tenant.id}: HTTP ${sent.status} ${JSON.stringify(sent.body)}`);
    return;
  }

  // A document ends ready or failed; failed usually means the embedding
  // provider refused the call.
  const deadline = start + 3 * 60 * 1000;
  let status = '';
  while (Date.now() < deadline) {
    const polled = app(tenant, 'GET', `/v1/rag/documents/${documentID}`, null, { key: key.secret, endpoint: 'rag_document_get', expectAny: true });
    status = (polled.body && polled.body.status) || '';
    if (status === 'ready' || status === 'failed') {
      break;
    }
    sleep(2);
  }
  documentReady.add(status === 'ready' ? 1 : 0);
  if (status === 'ready') {
    ingestDuration.add(Date.now() - start);
  } else {
    console.error(`document ${documentID} ended "${status}"`);
  }
}

export function teardown(data) {
  let refused = 0;
  for (const { tenant, key, collectionID } of data.workspaces) {
    const dropped = app(tenant, 'DELETE', `/v1/rag/collections/${collectionID}`, null, { key: key.secret, endpoint: 'rag_collection_delete', expectAny: true });
    if (dropped.status !== 204 && dropped.status !== 200 && dropped.status !== 404) {
      refused++;
      console.error(`deleting collection ${collectionID}: HTTP ${dropped.status}`);
    }
    if (!revokeApiKey(tenant, key.id)) {
      refused++;
    }
  }
  refused += deleteTenants(data.workspaces.map((w) => w.tenant));
  if (refused > 0) {
    throw new Error(`${refused} cleanup calls were refused; see the log above`);
  }
}
