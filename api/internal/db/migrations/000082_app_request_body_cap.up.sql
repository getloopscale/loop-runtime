-- The largest request body, in MiB, an app route takes (getloopscale/loop-runtime#678). The
-- API renders it on each route as a Traefik buffering middleware (api/internal/manifests),
-- so a body over it gets 413 at the edge and never reaches the app.
--
-- What other platforms publish (read 2026-12-17):
--   - Cloud Run: 32 MiB per HTTP/1 request, no limit with an HTTP/2 server
--     (docs.cloud.google.com/run/quotas);
--   - Vercel Functions: 4.5 MB, 20 MiB in beta on Pro and Enterprise
--     (vercel.com/docs/functions/limitations);
--   - Netlify Functions: 6 MB buffered (docs.netlify.com/build/functions/configuration);
--   - Fly.io buffers 10 MB at its edge and streams past it; Heroku, Railway and Render
--     publish no body cap.
-- None of them changes the cap with the plan, apart from Vercel's beta, so every plan has
-- the same one. A plan row is still read, so a plan can get another cap without code.
--
-- 32 MiB is Cloud Run's, the largest of the published caps above. The
-- edge buffers the whole body before it forwards it, past 1 MiB (memRequestBodyBytes) on
-- disk, as Traefik's buffering docs say. They do not say where; the Traefik pod writes
-- only to its /tmp and /data, emptyDirs with no size limit on the node's disk. 100 uploads at
-- the cap at once take 3.2 GiB of one node's disk, against about 386 GiB allocatable on a
-- staging cell node (kubectl, 2026-12-17).
BEGIN;

INSERT INTO plan_limits (plan, metric, hard_limit, soft_limit) VALUES
    ('starter',    'app_request_body_mb', 32, NULL),
    ('pro',        'app_request_body_mb', 32, NULL),
    ('team',       'app_request_body_mb', 32, NULL),
    ('enterprise', 'app_request_body_mb', 32, NULL)
ON CONFLICT (plan, metric) DO NOTHING;

COMMIT;
