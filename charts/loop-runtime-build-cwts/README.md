# loop-runtime-build-cwts

Argo `ClusterWorkflowTemplate`s for the LoopRuntime build pipeline (source clone + build cache
save/restore). Install-config-contract surface: this chart consumes a build secret **by
reference** (it owns none) and ships a fail-fast `values.schema.json` (root
`additionalProperties:false`).

## Install

```bash
helm install loop-runtime-build-cwts oci://ghcr.io/getloopscale/charts/loop-runtime-build-cwts \
  --namespace <build-namespace> \
  -f values-<env>.yaml
```

## Required secret (by reference)

The build CWTs copy sources and caches with `build-object`. On Amazon S3 they sign as
the IRSA role of the workflow ServiceAccount and read no Secret. With an external
S3-compatible store (`objectStorage.credentials: secret`), `objectStorage.endpoint` is
required and the key pair comes from an operator-provided K8s Secret via
`envFrom: secretRef`. See [`SECRETS.md`](SECRETS.md) for the required keys and
[`examples/eso-minio.yaml`](examples/eso-minio.yaml) for an ESO recipe.

- Default referenced secret: `loop-runtime-minio-credentials`.
- Override: `--set objectStorage.existingSecret=<your-secret-name>` (existingSecret floor:
  any backend supplies it; no secret value ever lives in git/artifact).

## Schema fail-fast

`values.schema.json` rejects unknown top-level keys (`additionalProperties:false`): a
typo'd Helm value fails `helm install` instead of being silently ignored.
