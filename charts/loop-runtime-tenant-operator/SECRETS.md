# loop-runtime-tenant-operator — Secret manifest (install-config-contract)

The `loop-runtime-tenant-operator` chart consumes credentials **by reference** (`--set secrets.existingSecret=<name>`), never inline.
Populate via ESO (`examples/eso-*.yaml`) / CSI / sops / kubectl — per-install in your target's native store.

> kubeconfigs are NOT here — they are platform-mounted (`loop-runtime-cluster-kubeconfigs` volume, EC-1).

Set-equal to the rendered Secret keys (hermetic Go guard). `openssl rand -hex 32` where noted.

| Key | How to obtain | Description |
|---|---|---|
| `DIGITALOCEAN_TOKEN` | from DO | tenant-operator credential |
| `GITEA_TOKEN` | gitea API token | tenant-operator credential |
| `REGISTRY_DOCKER_CONFIG` | docker config json | tenant-operator credential |
