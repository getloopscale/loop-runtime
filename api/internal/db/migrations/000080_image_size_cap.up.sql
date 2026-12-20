-- The size cap of the image a build pushes, in MiB of compressed layers as ECR
-- reports them (imageSizeInBytes) (#681). When a build completes, the API
-- measures each image it built and refuses, and deletes, one over the cap of
-- the tenant's plan, before any release.
--
-- Every plan has a finite cap, enterprise included: a node pulls and unpacks
-- the whole image on a cold start, and holds two versions during a rollout.
-- The enterprise cap is the ceiling a preprod cell node fits (2026-12-17):
--   - disk: a 50 GiB root volume (infra-modules eks-cluster disk_size default);
--     the kubelet collects images above 85% of it (imageGCHighThresholdPercent
--     default), so 42.5 GiB hold images;
--   - platform images on a staging cell node unpack to 2.29 GiB (measured with
--     containerd: snapshot usage of each image's layer chain);
--   - unpacking ratio: every tenant image on staging (node:22 base) unpacks to
--     2.97 times its compressed layers; the 24 platform images of a cell node
--     to 2.70 times in total, 4.05 at most (same measurement, 2026-12-17);
--   - two versions of a 6 GiB image at 2.97x take 35.6 GiB, which with the
--     platform's 2.29 GiB leaves 4.6 GiB for logs and emptyDir volumes;
--   - pull on t3.large: 0.512 Gbps baseline network (DescribeInstanceTypes),
--     about 101 s for 6 GiB, and 86.9 MB/s baseline EBS throughput, about
--     220 s to write the 17.8 GiB it unpacks to.
-- Starter 1 GiB and Pro/Team 4 GiB are the first cut, to be calibrated against
-- what tenants push.
BEGIN;

INSERT INTO plan_limits (plan, metric, hard_limit, soft_limit) VALUES
    ('starter',    'image_size_mb', 1024, NULL),
    ('pro',        'image_size_mb', 4096, NULL),
    ('team',       'image_size_mb', 4096, NULL),
    ('enterprise', 'image_size_mb', 6144, NULL)
ON CONFLICT (plan, metric) DO NOTHING;

COMMIT;
