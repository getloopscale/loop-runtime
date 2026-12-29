// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"fmt"
	"slices"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// DeliveryAuthorization is what the registration of an environment on a cell that delivers
// by operator must list for a release of the input to be admitted: the hosts its routes and
// certificates are for, and every Secret its certificates, routes and pods name. The cell's
// admission policy (loop-runtime-cell-operator-writes) refuses anything else, and the
// registration's Secrets resolve only in the environment's own namespace, so a name here
// never reaches another environment's Secret.
type DeliveryAuthorization struct {
	// Hosts are sorted and distinct.
	Hosts []string
	// Secrets are sorted and distinct.
	Secrets []string
}

// AuthorizationOf derives the authorization from the same names the renderer gives the
// objects of a snapshot of input: one derivation, so the registration and the release cannot
// drift apart (#1884). A run renders nothing and adds nothing. A custom domain adds its host,
// and its certificate Secret when the cell issues that certificate: neither when Cloudflare
// manages it nor the certificate when loop-edge terminates its TLS.
func AuthorizationOf(input RenderInput) (DeliveryAuthorization, error) {
	var hosts, secrets []string
	for _, app := range input.Apps {
		if app.Type == ServiceTypeRun {
			continue
		}
		for _, pin := range appSecretPins(input, app) {
			secrets = append(secrets, pinnedSecretName(input.ProjectID, app.Name, pin))
		}
		if !appIsRouted(app.Type) {
			continue
		}
		cert, err := naming.AppCertSecretName(input.ProjectID, app.Name)
		if err != nil {
			return DeliveryAuthorization{}, fmt.Errorf("manifests: authorize app %q: %w", app.Name, err)
		}
		hosts = append(hosts, appHostname(input.TenantID, input.ProjectID, app.Name, input.Environment, input.BaseDomain))
		secrets = append(secrets, cert)
		for _, cd := range app.CustomDomains {
			hosts = append(hosts, cd.Domain)
			if !cd.CFManaged && !input.CustomDomainTLSAtEdge {
				_, cdCert := domainResourceNames(cd.Domain)
				secrets = append(secrets, cdCert)
			}
		}
	}
	slices.Sort(hosts)
	slices.Sort(secrets)
	return DeliveryAuthorization{Hosts: slices.Compact(hosts), Secrets: slices.Compact(secrets)}, nil
}
