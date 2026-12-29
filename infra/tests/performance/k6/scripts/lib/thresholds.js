// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// Load targets for the k6 suite.
//
// Every number below states where it comes from. There are three origins:
//
//   - Decision B5 of the AWS pre-production plan, approved by the owner on
//     2026-12-15: deploy p95 under 300 s and the nominal load.
//   - A Sloth SLO in infra/sloth/. The k6 threshold repeats the SLO objective,
//     and infra/tests/unit/load_targets_match_slos_test.go fails when the two
//     drift apart. Change the SLO and the threshold together.
//   - No recorded decision. These came with the first version of the suite
//     (dbd8a71ac, 2026-04-10) and stay as guards that fail a run which fell
//     apart. They are not targets anyone agreed to; do not quote them as such.
//
// A breached threshold makes k6 exit non-zero.
//
// This file must stay free of k6 imports: the unit test evaluates it in Node.

// Nominal load. Origin: decision B5 (50 tenants, each pushing every 10 minutes).
// The L2 script derives its arrival rate from these two numbers.
export const nominalLoad = {
  tenants: 50,
  pushIntervalMinutes: 10,
};

export const base = {
  // Origin: no recorded decision (guard).
  'http_req_failed':   ['rate<0.01'],
  // Origin: no recorded decision (guard).
  'http_req_duration': [
    'p(50)<2000',
    'p(95)<10000',
    'p(99)<30000',
  ],

  // Origin: Sloth SLO api-availability (infra/sloth/api-availability.yaml),
  // 99.9% of API requests without a 5xx.
  'loop_runtime_api_server_error': ['rate<=0.001'],

  // Generator health. Under an arrival-rate executor, dropped iterations mean
  // k6 hit its maxVUs ceiling and silently sent less load than planned, which
  // makes any SLO claim from the run false. `dropped_iterations` is a Counter,
  // so the bound is `count<` (a `rate<` bound would never fire).
  // Origin: no recorded decision (guard); the k6loadrigor gate requires it here.
  'dropped_iterations': ['count<100'],

  // Origin: Sloth SLO build-pipeline-success (infra/sloth/build-pipeline.yaml), 99%.
  'loop_runtime_build_succeeded':   ['rate>=0.99'],
  // Origin: Sloth SLO deploy-success-rate (infra/sloth/deploy-success.yaml), 99.5%.
  // The suite counts a deploy as a success when the app answers 200 at its URL.
  'loop_runtime_app_verified':      ['rate>=0.995'],
  // A rate or a percentile with no sample passes, so a run whose uploads were all
  // refused met every target in this file. A run proves nothing until one app is live.
  // Origin: no recorded decision (guards).
  'loop_runtime_app_live_total':    ['count>=1'],
  'loop_runtime_upload_success':    ['rate>0.99'],
  // Origin: decision B5, and the Sloth SLO deploy-latency-5m
  // (infra/sloth/deploy-latency.yaml): 95% of deploys under 300 s.
  'loop_runtime_deploy_duration_ms': ['p(95)<300000'],

  // Origin: no recorded decision (guards).
  'loop_runtime_build_submit_success':     ['rate>0.99'],
  'loop_runtime_project_created':          ['rate>0.99'],
  'loop_runtime_upload_duration_ms':       ['p(95)<10000'],
  'loop_runtime_build_submit_duration_ms': ['p(95)<2000'],
  'loop_runtime_app_verify_duration_ms':   ['p(95)<120000'],
};

// Per-level overrides. Every level runs the base targets: the SLOs do not get
// looser as load grows. A level that needs its own number needs a recorded
// decision first, and an override here replaces the base entry for that metric.
export const perLevel = {
  l1: {},
  l2: {},
  l3: {},
  l4: {},
  l5: {},
};

/**
 * Returns the thresholds for a load level, for a script's options.thresholds.
 *
 * @param {keyof typeof perLevel} level
 * @returns {object} threshold map
 */
export function thresholdsFor(level) {
  if (!(level in perLevel)) {
    throw new Error(`unknown load level ${level}`);
  }
  return Object.assign({}, base, perLevel[level]);
}
