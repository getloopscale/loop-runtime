-- Enterprise Accounts create as many teams as they need, like every other
-- limit of that plan (000002 gives enterprise a NULL hard_limit on projects,
-- environments, builds and seats). 000076 left the row out while the cap was
-- open, and a missing row denies every team (getloopscale/loop-console#487).
INSERT INTO plan_limits (plan, metric, hard_limit, soft_limit) VALUES
    ('enterprise', 'tenants', NULL, NULL)
ON CONFLICT (plan, metric) DO UPDATE SET hard_limit = NULL, soft_limit = NULL;
