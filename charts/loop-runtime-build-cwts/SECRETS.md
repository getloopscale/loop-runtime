# loop-runtime-build-cwts — Secrets manifest (install-config-contract)

The `loop-runtime-build-cwts` chart owns NO secret. Its build steps (Argo `ClusterWorkflowTemplate`s
`loop-runtime-clone` / cache-save / cache-restore) consume an **operator-provided** K8s Secret
**by reference** (`envFrom: secretRef`) — the existingSecret floor (anti-lock-in): the chart's
contract is "a Secret with these keys must exist", not "the chart creates the secret". Any
backend (ESO / CSI / sops / `kubectl create secret`) may supply it.

An IRSA release (`objectStorage.credentials: irsa`, the default and the Amazon S3
profile) reads no Secret: the steps sign as the role of the workflow ServiceAccount.

A release with a key pair (`objectStorage.credentials: secret`) reaches an external
S3-compatible store at `objectStorage.endpoint`, which the schema requires, and reads
the keys from:

**Referenced Secret:** `loop-runtime-minio-credentials` (the name the API's SBOM step
also reads; it holds the keys of the external store, not of an in-cluster MinIO)

Override the name with `--set objectStorage.existingSecret=<name>`.

## Required keys

The referenced Secret MUST provide these keys, consumed via `envFrom` by `build-object`
(`api/cmd/build-object`) in the clone and cache steps:

| Key | Plane | Description |
|---|---|---|
| `AWS_ACCESS_KEY_ID` | secret | Access key id of the external store |
| `AWS_SECRET_ACCESS_KEY` | secret | Secret access key of the external store |

The endpoint and region are chart values (`objectStorage.endpoint`, `objectStorage.region`),
not Secret keys.

## How to provide it

- **ESO (recommended):** see [`examples/eso-minio.yaml`](examples/eso-minio.yaml) — a `ClusterSecretStore` + `ExternalSecret` materializing `loop-runtime-minio-credentials` from your backend (OpenBao / AWS SM / GCP SM).
- **Direct:** `kubectl create secret generic loop-runtime-minio-credentials --from-literal=AWS_ACCESS_KEY_ID=... --from-literal=AWS_SECRET_ACCESS_KEY=...`
- **Never** commit secret values to git/artifact — the secret lives in the target cluster's native store (anti-lock-in ADR).
