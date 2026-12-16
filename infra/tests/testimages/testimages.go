// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopScale Authors

// Package testimages names the container images the Docker-based tests run. CI pulls them on
// shared runner addresses, where anonymous Docker Hub pulls get rate limited (#650), so each
// one comes from a mirror and is pinned by digest: the content cannot change under a tag.
package testimages

const (
	// Postgres is the server database-bootstrap runs the roles SQL with: the same tag as
	// infra/helm/database-bootstrap/values.yaml.
	Postgres = "postgres:16.10-alpine3.22"

	// Promtail is the appVersion of the promtail chart 6.16.6 the helmfiles install.
	Promtail = "docker.io/grafana/promtail:3.0.0"

	// OpenBao is the server version the openbao chart installs.
	OpenBao = "quay.io/openbao/openbao:2.5.4"
)

// All is every image the tests pull.
var All = []string{Postgres, Promtail, OpenBao}
