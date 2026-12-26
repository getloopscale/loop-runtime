# loop-edge

The Caddy fleet that serves tenants' custom domains. The decision behind it is in
`docs/decisions/2026-11-26-customer-domains-at-the-edge.md`.

A customer points a CNAME at the fleet's load balancer. At the first request for the host,
Caddy asks the resolver in its pod which cell serves the host. The resolver
(`api/cmd/edge-resolver`) answers from its copy of the routes store the API writes, a CloudFront
KeyValueStore, and rereads the store every 30 seconds. If the host has a cell, Caddy obtains a
certificate for it and proxies the request to that cell. Names under the platform's own domains
are refused before a certificate is asked for. The API is not on this path, so the fleet keeps
serving while the API is down. While the store cannot be read, the last good copy serves for at
most an hour; after that the resolver refuses every host and the pod is no longer ready.

## What it needs

- The `loop-edge` image (`infra/images/loop-edge`): Caddy built with the Redis storage module,
  and the edge resolver. Stock Caddy refuses the configuration this chart writes.
- A Redis or Valkey every pod reaches. Certificates, ACME accounts and the locks that keep
  two pods from asking for the same certificate live there, so pods hold no state.
  When a private authority signs the store's certificate, `storage.caConfigMap` names it.
- An IAM role the `loop-edge` ServiceAccount assumes (IRSA) that may read the routes store.
  infra-live's `identity/core-loop-edge` creates it.
- A load balancer that passes TCP 80 and 443 through. The default Service annotations ask the
  AWS Load Balancer Controller for an internet-facing network load balancer. Port 80 has to be
  public: the ACME HTTP challenge arrives there.

## Required values

| Value | Meaning |
|---|---|
| `image.tag` | The image tag CI published. |
| `platformDomains` | The platform's domains. No name equal to or under them gets a certificate here. |
| `acme.email` | The contact of the ACME account (not needed with `acme.issuer: internal`). |
| `storage.host` | The Redis or Valkey host. |
| `cells` | Each cell and the host its load balancer answers for. |
| `resolver.kvsArn` | The routes store, the KeyValueStore the API writes. |
| `serviceAccount.roleArn` | The IAM role the resolver reads the store as. |

`values.yaml` documents the rest.

## Limits

- The visitor's address is not passed on: the chart does not configure PROXY protocol, and
  what the cell sees depends on how the load balancer preserves the client address.
- `acme.issuer: internal` issues from Caddy's own authority, which no browser trusts. It is
  for an environment with no public address, where it still exercises the lookup, the shared
  store and the proxying.
- A changed Caddyfile rolls the pods. Caddy runs without its admin endpoint.
