-- The size cap of the image a build pushes, in MiB of compressed layers as ECR
-- reports them (imageSizeInBytes) (#681). When a build completes, the API
-- measures each image it built and refuses, and deletes, one over the cap of
-- the tenant's plan, before any release.
--
-- Every plan has a finite cap, enterprise included: a node pulls and unpacks
-- the whole image on a cold start, and holds two versions during a rollout.
-- The enterprise cap is the ceiling a preprod cell node fits (measured
-- 2026-12-17):
--   - disk: 50 GiB root volume (infra-modules eks-cluster disk_size default);
--     the kubelet collects images above 85% of it (imageGCHighThresholdPercent
--     default), so 42.5 GiB hold images;
--   - platform images on a staging cell node: 1.1 GiB (status.images);
--   - two versions of an 8 GiB image unpacked at 2.5x (assumed, typical gzip
--     ratio of image layers) take 40 GiB, which leaves the platform its room;
--   - pull on t3.large: 0.512 Gbps baseline network (DescribeInstanceTypes),
--     about 134 s for 8 GiB, and 86.9 MB/s baseline EBS throughput to unpack.
-- Starter 1 GiB and Pro/Team 4 GiB are the first cut, to be calibrated against
-- what tenants push.
BEGIN;

INSERT INTO plan_limits (plan, metric, hard_limit, soft_limit) VALUES
    ('starter',    'image_size_mb', 1024, NULL),
    ('pro',        'image_size_mb', 4096, NULL),
    ('team',       'image_size_mb', 4096, NULL),
    ('enterprise', 'image_size_mb', 8192, NULL)
ON CONFLICT (plan, metric) DO NOTHING;

COMMIT;
