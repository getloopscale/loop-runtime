// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// The app every load test deploys: bundle.tar.gz next to this file, a gzipped
// tar of infra/tests/livetest/dogfood/fixtures/env-probe, the app the staging
// journeys deploy (a Node server on port 3000 that answers 200 at /health).
// infra/tests/runner/run-k6.sh builds it, and `k6 archive` carries it inside the
// archive the cluster runs. k6 reads files only while the script loads, so this
// module reads it at import and every script shares it.
//
// services.json is the fixture's own manifest, copied beside the bundle, so the
// suite uploads the manifest the API accepts from the journeys.

/** @type {{ source: ArrayBuffer, manifest: any }} */
export const bundle = {
  source: open('./bundle.tar.gz', 'b'),
  manifest: JSON.parse(open('./services.json')),
};
