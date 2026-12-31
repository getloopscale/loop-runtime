// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects

import (
	"context"
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// ProjectDeleteDomains is the custom-domain store as project deletion needs it: the domains
// of the project, or of one of its environments, and the compare-and-set status move that
// hands one to the domain provisioner (ISP).
type ProjectDeleteDomains interface {
	ListByTenant(ctx context.Context, tenantID string, filter ports.DomainListFilter) ([]ports.CustomDomain, int, error)
	TransitionStatus(ctx context.Context, domain, expectedStatus, newStatus string) error
}

// domainPage is how many domains removeCustomDomains reads at a time.
const domainPage = 100

// domainMachine is the custom-domain lifecycle (pkg/statemachine/domain.go). The step names
// the event, never the status it leads to.
var domainMachine = statemachine.NewDomainMachine()

// removeCustomDomains hands every custom domain of the project, or of the environment being
// deleted, to the domain provisioner, and waits until it removed them all. The rows are not
// deleted here: a domain also has a GitOps route, an edge certificate and, for a domain
// whose DNS Cloudflare serves, a zone, and the provisioner's removal is what takes them
// away (the trigger on custom_domains wakes it at the commit). A domain in removing is
// already off the edge (ListActiveHosts reads only active ones), so the host stops resolving
// to the cell at this step's first attempt.
//
// It returns ErrDeletionWaiting while any domain is left. A status move that fails, for
// instance because the provisioner or the health checker moved the domain at the same time,
// fails the attempt and the next one reads the domain again.
func (d *ProjectDeleter) removeCustomDomains(ctx context.Context, req ProjectDeleteInput, name string) error {
	left := 0
	for offset := 0; ; {
		page, total, err := d.domains.ListByTenant(ctx, req.TenantID, ports.DomainListFilter{
			Project:     name,
			Environment: req.Environment,
			Limit:       domainPage,
			Offset:      offset,
		})
		if err != nil {
			return fmt.Errorf("project delete: list the custom domains of %s: %w", name, err)
		}
		left = total
		for _, domain := range page {
			if domain.Status == string(statemachine.DomainRemoving) {
				continue
			}
			next, err := domainMachine.TryTransition(statemachine.State(domain.Status), statemachine.DomainRemove)
			if err != nil {
				return fmt.Errorf("project delete: remove the custom domain %s of %s: %w", domain.Domain, name, err)
			}
			if err := d.domains.TransitionStatus(ctx, domain.Domain, domain.Status, string(next)); err != nil {
				return fmt.Errorf("project delete: remove the custom domain %s of %s: %w", domain.Domain, name, err)
			}
		}
		offset += len(page)
		if len(page) == 0 || offset >= total {
			break
		}
	}
	if left > 0 {
		return fmt.Errorf("project delete: %d custom domains of %s are being removed by the domain provisioner: %w",
			left, name, ErrDeletionWaiting)
	}
	return nil
}
