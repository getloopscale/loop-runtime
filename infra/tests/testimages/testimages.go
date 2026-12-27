// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopScale Authors

// Package testimages names the container images the Docker-based tests run. CI pulls them on
// shared runner addresses, where anonymous Docker Hub pulls get rate limited (#650), so each
// one comes from a mirror and is pinned by digest: the content cannot change under a tag.
package testimages

const (
	// Postgres is the server database-bootstrap runs the roles SQL with: the same tag as
	// infra/helm/database-bootstrap/values.yaml.
	Postgres = "mirror.gcr.io/library/postgres:16.10-alpine3.22@sha256:029660641a0cfc575b14f336ba448fb8a75fd595d42e1fa316b9fb4378742297"

	// Promtail is the appVersion of the promtail chart 6.16.6 the helmfiles install.
	Promtail = "mirror.gcr.io/grafana/promtail:3.0.0@sha256:d3de3da9431cfbe74a6a94555050df5257f357e827be8e63f8998d509c37af8b"

	// OpenBao is the server version the openbao chart installs.
	OpenBao = "quay.io/openbao/openbao:2.5.4@sha256:436eaf9778cad75507ff70ea26ace30dcbe15606e619ac3823495663d7f7c115"

	// Alpine is the base of the loopedge image (infra/images/loop-edge/Dockerfile). The edge
	// test runs the staging host's Caddy binary and the edge resolver in it.
	Alpine = "mirror.gcr.io/library/alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2"
)

// All is every image the tests pull.
var All = []string{Postgres, Promtail, OpenBao, Alpine}
