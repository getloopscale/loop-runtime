// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// Shared LoopRuntime client for the k6 suite.
//
// Every caller goes through the path a customer takes (#527):
//
//   - A test tenant is a real account: Kratos registration, then loop-console
//     exchanges the session for a bearer token, the first token creates the
//     team, and the first project creates its Tenant CR. Nothing is written to
//     the database by hand.
//   - Every API call carries that bearer token. There is no service-auth
//     shortcut.
//   - A deploy is the CLI's: upload the source with its services.json, submit
//     the build, wait for SUCCEEDED, wait for the release to be the active one
//     and get 200 from the app's URL.
//   - At the end the owner deletes each tenant through DELETE /api/v1/tenants/{id}.
//
// Every function returns plain values and records k6 metrics; none throws on a
// non-2xx answer, except the seeding, which cannot go on without its tenants.

import http, { CookieJar } from 'k6/http';
import { check, sleep } from 'k6';
import { Counter, Trend, Rate } from 'k6/metrics';

/* ------------------------------------------------------------------ */
/* Configuration                                                       */
/* ------------------------------------------------------------------ */

// Kratos' public URL, where an account registers.
export const AUTH_URL = __ENV.K6_AUTH_URL || 'https://auth.staging.getloopscale.com';
// loop-console's backend, which exchanges a Kratos session for a bearer token.
export const CLOUD_URL = __ENV.K6_CLOUD_URL || 'https://cloud.staging.getloopscale.com';
// The console's app host, which serves /v1/sandboxes, /v1/api-keys and /v1/rag.
export const APP_URL = __ENV.K6_APP_URL || 'https://app.staging.getloopscale.com';
// The API as a customer reaches it: the console's /engine proxy, the CLI's
// LOOPSCALE_URL. The proxy checks the bearer token and signs the call to the API.
export const API_URL = __ENV.K6_API_URL || `${APP_URL}/engine`;
// The API's own health route. In the cluster it is the Service on port 3001;
// from outside, https://api.<domain>/api/v1/health.
export const HEALTH_URL = __ENV.K6_HEALTH_URL || 'http://loop-runtime-api.loop-runtime-system.svc.cluster.local:3001/api/v1/health';
// Names this run's accounts and projects, so two runs never collide.
export const RUN_ID = __ENV.K6_RUN_ID || `${Date.now().toString(36)}`;

/* ------------------------------------------------------------------ */
/* Custom metrics                                                      */
/* ------------------------------------------------------------------ */

// Referenced by thresholds.js; keep the names stable.
export const buildSubmitSuccess = new Rate('loop_runtime_build_submit_success');
export const buildSucceeded = new Rate('loop_runtime_build_succeeded');
export const projectCreated = new Rate('loop_runtime_project_created');

export const uploadDuration = new Trend('loop_runtime_upload_duration_ms', true);
export const buildSubmitDuration = new Trend('loop_runtime_build_submit_duration_ms', true);
// From the build's submission to its release being the active one: the span
// the Sloth SLO deploy-latency-5m measures ("build to live URL").
export const deployDuration = new Trend('loop_runtime_deploy_duration_ms', true);

export const appVerified = new Rate('loop_runtime_app_verified');
// From the release being active to the first 200 at the app's URL.
export const appVerifyDuration = new Trend('loop_runtime_app_verify_duration_ms', true);

// Every API answer feeds this rate: 1 for a 5xx, 0 otherwise. It is the k6
// side of the Sloth SLO api-availability (see thresholds.js).
export const apiServerError = new Rate('loop_runtime_api_server_error');

export const admissionReject = new Counter('loop_runtime_admission_reject_total');
export const planLimitReject = new Counter('loop_runtime_plan_limit_reject_total');
export const lockConflict = new Counter('loop_runtime_lock_conflict_total');
export const tenantsSeeded = new Counter('loop_runtime_tenants_seeded_total');
export const tenantsDeleted = new Counter('loop_runtime_tenants_deleted_total');

// A poll that sees a non-200 while it waits is expected, not a failed request.
const pollingIsExpected = http.expectedStatuses({ min: 200, max: 599 });

/* ------------------------------------------------------------------ */
/* Requests                                                            */
/* ------------------------------------------------------------------ */

/**
 * @typedef {{ email: string, token: string, id: string }} Tenant
 * @typedef {{ status: number, body: any }} Answer
 */

function safeJSON(body) {
  if (typeof body !== 'string' || body === '') {
    return null;
  }
  try {
    return JSON.parse(body);
  } catch (_) {
    return null;
  }
}

/**
 * One call to the API on behalf of a tenant.
 *
 * @param {Tenant} tenant
 * @param {string} method
 * @param {string} path
 * @param {any} [payload] an object, sent as JSON
 * @param {{ endpoint?: string, headers?: object, expectAny?: boolean }} [opts]
 * @returns {Answer}
 */
export function api(tenant, method, path, payload, opts) {
  opts = opts || {};
  const headers = Object.assign({ Authorization: `Bearer ${tenant.token}` }, opts.headers || {});
  let body = null;
  if (payload !== undefined && payload !== null) {
    if (typeof payload === 'object') {
      body = JSON.stringify(payload);
      headers['Content-Type'] = 'application/json';
    } else {
      body = payload;
    }
  }
  if (method !== 'GET' && !headers['Idempotency-Key']) {
    headers['Idempotency-Key'] = uuid();
  }
  /** @type {import('k6/http').Params} */
  const params = { headers, tags: { endpoint: opts.endpoint || path.split('?')[0] } };
  if (opts.expectAny) {
    params.responseCallback = pollingIsExpected;
  }
  const res = http.request(method, `${API_URL}${path}`, body, params);
  apiServerError.add(res.status >= 500 ? 1 : 0);
  return { status: res.status, body: safeJSON(/** @type {string} */ (res.body)) };
}

/** @returns {string} a random RFC 4122 version 4 identifier */
export function uuid() {
  const hex = '0123456789abcdef';
  let out = '';
  for (let i = 0; i < 36; i++) {
    if (i === 8 || i === 13 || i === 18 || i === 23) {
      out += '-';
    } else if (i === 14) {
      out += '4';
    } else if (i === 19) {
      out += hex[8 + Math.floor(Math.random() * 4)];
    } else {
      out += hex[Math.floor(Math.random() * 16)];
    }
  }
  return out;
}

/* ------------------------------------------------------------------ */
/* Tenants: a real signup, and a real deletion                         */
/* ------------------------------------------------------------------ */

function randomPassword() {
  const alphabet = 'ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789';
  let out = '';
  for (let i = 0; i < 32; i++) {
    out += alphabet[Math.floor(Math.random() * alphabet.length)];
  }
  return out;
}

function flowField(flow, name) {
  const nodes = (flow && flow.ui && flow.ui.nodes) || [];
  for (const node of nodes) {
    if (node.attributes && node.attributes.name === name) {
      return node.attributes.value || '';
    }
  }
  return '';
}

/**
 * Registers a new account and returns it as a tenant: Kratos' browser
 * registration flow, loop-console's session exchange, and the team the first
 * token creates. The address is at Resend's delivery sink, which accepts the
 * verification mail and delivers it nowhere.
 *
 * @param {string} label
 * @returns {Tenant}
 */
export function signUp(label) {
  const jar = new CookieJar();
  const email = `delivered+k6-${RUN_ID}-${label}@resend.dev`;
  const accept = { Accept: 'application/json' };

  const started = http.get(`${AUTH_URL}/self-service/registration/browser`, { jar, headers: accept, redirects: 0, tags: { endpoint: 'kratos_registration' } });
  const flow = safeJSON(/** @type {string} */ (started.body));
  if (started.status !== 200 || !flow || !flow.ui) {
    throw new Error(`registration flow for ${email}: HTTP ${started.status}`);
  }
  const registered = http.post(flow.ui.action, JSON.stringify({
    method: 'password',
    password: randomPassword(),
    csrf_token: flowField(flow, 'csrf_token'),
    traits: { email, name: `k6 ${label}` },
  }), { jar, headers: Object.assign({ 'Content-Type': 'application/json' }, accept), redirects: 0, tags: { endpoint: 'kratos_registration' } });
  if (registered.status !== 200) {
    throw new Error(`registration of ${email}: HTTP ${registered.status}: ${String(registered.body).slice(0, 300)}`);
  }

  // loop-console exchanges at most 10 sessions a minute per client address and
  // says when to come back.
  let token = '';
  for (let attempt = 0; attempt < 20 && !token; attempt++) {
    const exchanged = http.post(`${CLOUD_URL}/v1/auth/session/token`, '{}', {
      jar,
      headers: Object.assign({ 'Content-Type': 'application/json' }, accept),
      tags: { endpoint: 'session_exchange' },
      responseCallback: http.expectedStatuses(200, 429),
    });
    if (exchanged.status === 200) {
      const answer = safeJSON(/** @type {string} */ (exchanged.body));
      token = (answer && answer.access_token) || '';
      if (!token) {
        throw new Error(`the session exchange for ${email} returned no access_token`);
      }
    } else if (exchanged.status === 429) {
      const reset = parseInt(/** @type {string} */ (exchanged.headers['X-Ratelimit-Reset'] || '0'), 10);
      const wait = reset > 0 ? Math.max(1, reset - Math.floor(Date.now() / 1000) + 1) : 5;
      sleep(Math.min(wait, 60));
    } else {
      throw new Error(`the session exchange for ${email}: HTTP ${exchanged.status}`);
    }
  }
  if (!token) {
    throw new Error(`the session exchange for ${email} stayed rate limited`);
  }

  // The first token of a new account names its team.
  const tenant = { email, token, id: '' };
  const billing = api(tenant, 'GET', '/api/v1/billing', null, { endpoint: 'billing' });
  if (billing.status !== 200 || !billing.body || !billing.body.team) {
    throw new Error(`GET /api/v1/billing for ${email}: HTTP ${billing.status}`);
  }
  tenant.id = billing.body.team;
  tenantsSeeded.add(1);
  return tenant;
}

/**
 * Registers count accounts, named label-0 to label-(count-1).
 *
 * @param {number} count
 * @param {string} label
 * @returns {Tenant[]}
 */
export function seedTenants(count, label) {
  const tenants = [];
  for (let i = 0; i < count; i++) {
    tenants.push(signUp(`${label}-${i}`));
  }
  console.log(`seeded ${tenants.length} tenants for run ${RUN_ID}`);
  return tenants;
}

/**
 * Deletes each tenant's projects, which takes their apps down, then the tenant
 * itself, as its owner. The API keeps a deleted tenant for a grace period
 * before it purges it. Returns how many deletions were refused.
 *
 * @param {Tenant[]} tenants
 * @returns {number}
 */
export function deleteTenants(tenants) {
  let refused = 0;
  for (const tenant of tenants || []) {
    const listed = api(tenant, 'GET', '/api/v1/projects', null, { endpoint: 'list_projects', expectAny: true });
    const projects = (listed.body && listed.body.projects) || [];
    for (const project of projects) {
      const gone = api(tenant, 'DELETE', `/api/v1/projects/${encodeURIComponent(project.name)}`, null, { endpoint: 'delete_project', expectAny: true });
      if (gone.status !== 200 && gone.status !== 202 && gone.status !== 204 && gone.status !== 404) {
        refused++;
        console.error(`deleting project ${project.name} of ${tenant.id} answered HTTP ${gone.status}`);
      }
    }
    const answer = api(tenant, 'DELETE', `/api/v1/tenants/${encodeURIComponent(tenant.id)}`, null, { endpoint: 'delete_tenant', expectAny: true });
    if (answer.status === 200 || answer.status === 202 || answer.status === 204) {
      tenantsDeleted.add(1);
    } else {
      refused++;
      console.error(`deleting tenant ${tenant.id} (${tenant.email}) answered HTTP ${answer.status}`);
    }
  }
  return refused;
}

/* ------------------------------------------------------------------ */
/* Deploys                                                             */
/* ------------------------------------------------------------------ */

/**
 * Creates the project, or finds it when it already exists.
 *
 * @param {Tenant} tenant
 * @param {string} name
 * @returns {{ ok: boolean, status: number }}
 */
export function createProject(tenant, name) {
  const answer = api(tenant, 'POST', '/api/v1/projects', { name }, { endpoint: 'create_project', expectAny: true });
  let ok = answer.status === 200 || answer.status === 201;
  if (answer.status === 409) {
    ok = true; // created by an earlier iteration of this tenant
  } else if (answer.status === 402) {
    planLimitReject.add(1);
  }
  projectCreated.add(ok ? 1 : 0);
  if (!ok) {
    console.error(`create project ${name} for ${tenant.id}: HTTP ${answer.status} ${JSON.stringify(answer.body)}`);
  }
  return { ok, status: answer.status };
}

/**
 * The services.json the CLI uploads for one Node app on port 3000.
 *
 * @param {string} project
 * @returns {string}
 */
export function servicesJSON(project) {
  return JSON.stringify({
    version: 2,
    project,
    services: [{
      name: 'app', runtime: 'node', type: 'server', port: 3000,
      start: 'node server.js', healthcheck: '/health',
    }],
  });
}

/**
 * Uploads the source bundle with its manifest. sourceID is '' when the upload
 * was refused.
 * The manifest part goes first: the API refuses another order.
 *
 * @param {Tenant} tenant
 * @param {string} project
 * @param {ArrayBuffer} bundle a gzipped tar of the app
 * @returns {{ sourceID: string, status: number }}
 */
export function uploadSource(tenant, project, bundle) {
  const form = {
    services_json: http.file(servicesJSON(project), 'services.json', 'application/json'),
    bundle: http.file(bundle, 'bundle.tar.gz', 'application/octet-stream'),
  };
  const start = Date.now();
  const res = http.post(`${API_URL}/api/v1/source/upload`, form, {
    headers: { Authorization: `Bearer ${tenant.token}`, 'Idempotency-Key': uuid() },
    tags: { endpoint: 'source_upload' },
  });
  uploadDuration.add(Date.now() - start);
  apiServerError.add(res.status >= 500 ? 1 : 0);
  const body = safeJSON(/** @type {string} */ (res.body));
  if ((res.status === 200 || res.status === 201) && body && body.commit_sha) {
    return { sourceID: body.commit_sha, status: res.status };
  }
  console.error(`upload for ${project}: HTTP ${res.status} ${String(res.body).slice(0, 300)}`);
  return { sourceID: '', status: res.status };
}

/**
 * Submits a build of sourceID to the project's production environment.
 *
 * @param {Tenant} tenant
 * @param {string} project
 * @param {string} sourceID
 * @returns {{ buildID: string, status: number }}
 */
export function submitBuild(tenant, project, sourceID) {
  const start = Date.now();
  const answer = api(tenant, 'POST', '/api/v1/builds', {
    project_id: project,
    environment: 'production',
    commit_sha: sourceID,
    apps: [{ name: 'app', type: 'server', runtime: 'node', port: 3000, start: 'node server.js' }],
  }, { endpoint: 'submit_build', expectAny: true });
  buildSubmitDuration.add(Date.now() - start);
  const buildID = answer.status === 202 && answer.body && answer.body.build_id ? answer.body.build_id : '';
  buildSubmitSuccess.add(buildID ? 1 : 0);
  if (answer.status === 429) {
    admissionReject.add(1);
  } else if (answer.status === 409) {
    lockConflict.add(1);
  }
  if (!buildID) {
    console.error(`submit build for ${project}: HTTP ${answer.status} ${JSON.stringify(answer.body)}`);
  }
  return { buildID, status: answer.status };
}

/**
 * @param {Tenant} tenant
 * @param {string} buildID
 * @returns {{ status: number, buildStatus: string, error: string }}
 */
export function getBuildStatus(tenant, buildID) {
  const answer = api(tenant, 'GET', `/api/v1/builds/${encodeURIComponent(buildID)}`, null, { endpoint: 'get_build', expectAny: true });
  const body = answer.body || {};
  return { status: answer.status, buildStatus: body.status || 'UNKNOWN', error: body.error || '' };
}

/**
 * Polls a build until SUCCEEDED, FAILED or CANCELLED, or until timeoutMs.
 *
 * @param {Tenant} tenant
 * @param {string} buildID
 * @param {number} timeoutMs
 * @param {number} pollMs
 * @returns {{ ok: boolean, terminalState: string, durationMs: number }}
 */
export function pollBuildUntilDone(tenant, buildID, timeoutMs, pollMs) {
  const start = Date.now();
  const deadline = start + timeoutMs;
  let state = 'UNKNOWN';
  let error = '';
  while (Date.now() < deadline) {
    const r = getBuildStatus(tenant, buildID);
    state = r.buildStatus;
    error = r.error;
    if (state === 'SUCCEEDED' || state === 'FAILED' || state === 'CANCELLED') {
      break;
    }
    sleep(pollMs / 1000);
  }
  const ok = state === 'SUCCEEDED';
  buildSucceeded.add(ok ? 1 : 0);
  if (!ok) {
    console.error(`build ${buildID} ended ${state}: ${error}`);
  }
  return { ok, terminalState: state, durationMs: Date.now() - start };
}

/**
 * Waits until the release of buildID is the project's active one; returns the
 * app's URL, or '' on timeout.
 *
 * @param {Tenant} tenant
 * @param {string} project
 * @param {string} buildID
 * @param {number} timeoutMs
 * @returns {string}
 */
export function waitForActiveRelease(tenant, project, buildID, timeoutMs) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const answer = api(tenant, 'GET', `/api/v1/projects/${encodeURIComponent(project)}/status?environment=production`, null, { endpoint: 'project_status', expectAny: true });
    const release = answer.body && answer.body.active_release;
    if (answer.status === 200 && release && release.build_id === buildID) {
      return answer.body.url || '';
    }
    sleep(5);
  }
  console.error(`the release of ${buildID} in ${project} did not become active`);
  return '';
}

/**
 * Polls the app until it answers 200, or until timeoutMs.
 *
 * @param {string} url
 * @param {number} timeoutMs
 * @returns {boolean}
 */
export function verifyAppLive(url, timeoutMs) {
  const start = Date.now();
  while (Date.now() - start < timeoutMs) {
    const res = http.get(url, { tags: { endpoint: 'app_verify' }, timeout: '10s', responseCallback: pollingIsExpected });
    if (res.status === 200) {
      appVerified.add(1);
      appVerifyDuration.add(Date.now() - start);
      return true;
    }
    sleep(5);
  }
  appVerified.add(0);
  appVerifyDuration.add(Date.now() - start);
  console.error(`app at ${url} never answered 200`);
  return false;
}

/**
 * One whole deploy, as the CLI does it, with every metric recorded: create the
 * project (once per tenant and name), upload, build, wait for the release to be
 * active and for the app to answer.
 *
 * @param {Tenant} tenant
 * @param {string} project
 * @param {ArrayBuffer} bundle
 * @returns {boolean}
 */
export function deployApp(tenant, project, bundle) {
  if (!createProject(tenant, project).ok) {
    return false;
  }
  const { sourceID } = uploadSource(tenant, project, bundle);
  if (!sourceID) {
    return false;
  }
  const submitted = Date.now();
  const build = submitBuild(tenant, project, sourceID);
  if (!build.buildID) {
    return false;
  }
  if (!pollBuildUntilDone(tenant, build.buildID, 15 * 60 * 1000, 10 * 1000).ok) {
    return false;
  }
  const url = waitForActiveRelease(tenant, project, build.buildID, 10 * 60 * 1000);
  if (!url) {
    appVerified.add(0);
    return false;
  }
  deployDuration.add(Date.now() - submitted);
  return verifyAppLive(`${url.replace(/\/$/, '')}/health`, 2 * 60 * 1000);
}

/* ------------------------------------------------------------------ */
/* The console's app host: sandboxes, API keys and RAG                  */
/* ------------------------------------------------------------------ */

/**
 * One call to the console's app host (APP_URL), with the tenant's bearer token
 * or, when key is given, with that API key.
 *
 * @param {Tenant} tenant
 * @param {string} method
 * @param {string} path
 * @param {any} [payload] an object, sent as JSON
 * @param {{ endpoint?: string, key?: string, expectAny?: boolean, timeout?: string }} [opts]
 * @returns {Answer}
 */
export function app(tenant, method, path, payload, opts) {
  opts = opts || {};
  const headers = {
    Authorization: `Bearer ${opts.key || tenant.token}`,
    Accept: 'application/json',
  };
  let body = null;
  if (payload !== undefined && payload !== null) {
    body = JSON.stringify(payload);
    headers['Content-Type'] = 'application/json';
  }
  /** @type {import('k6/http').Params} */
  const params = { headers, tags: { endpoint: opts.endpoint || path.split('?')[0] } };
  if (opts.expectAny) {
    params.responseCallback = pollingIsExpected;
  }
  if (opts.timeout) {
    params.timeout = opts.timeout;
  }
  const res = http.request(method, `${APP_URL}${path}`, body, params);
  apiServerError.add(res.status >= 500 ? 1 : 0);
  return { status: res.status, body: safeJSON(/** @type {string} */ (res.body)) };
}

/**
 * Mints an API key for the tenant; returns its id and secret, or null.
 *
 * @param {Tenant} tenant
 * @param {string} name
 * @param {string[]} scopes
 * @returns {{ id: string, secret: string } | null}
 */
export function mintApiKey(tenant, name, scopes) {
  const answer = app(tenant, 'POST', '/v1/api-keys', { name, scopes }, { endpoint: 'mint_api_key' });
  if ((answer.status === 200 || answer.status === 201) && answer.body && answer.body.secret) {
    return { id: answer.body.id, secret: answer.body.secret };
  }
  console.error(`minting an API key for ${tenant.id}: HTTP ${answer.status}`);
  return null;
}

/**
 * @param {Tenant} tenant
 * @param {string} keyID
 * @returns {boolean} whether the key is gone
 */
export function revokeApiKey(tenant, keyID) {
  const answer = app(tenant, 'DELETE', `/v1/api-keys/${encodeURIComponent(keyID)}`, null, { endpoint: 'revoke_api_key', expectAny: true });
  return answer.status === 204 || answer.status === 200 || answer.status === 404;
}

/* ------------------------------------------------------------------ */
/* Health                                                              */
/* ------------------------------------------------------------------ */

export function healthCheck() {
  const res = http.get(HEALTH_URL, { tags: { endpoint: 'health' } });
  apiServerError.add(res.status >= 500 ? 1 : 0);
  return check(res, { 'health 200': (r) => r.status === 200 });
}
