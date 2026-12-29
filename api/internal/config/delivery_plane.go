// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package config

import (
	"fmt"
	"os"
	"strings"
)

// DeliveryPlaneEnv names the delivery plane of the install: the build cluster, the cells
// and what reaches them (Argo, Gitea, the tenant registry, the object store for sources).
const DeliveryPlaneEnv = "LOOP_RUNTIME_DELIVERY_PLANE"

// DeliveryPlane says whether the install builds and delivers tenant apps.
type DeliveryPlane string

const (
	// DeliveryPlaneCells is every install that deploys apps: it needs at least one connected
	// cell to boot. It is the default, and the zero value means it too.
	DeliveryPlaneCells DeliveryPlane = "cells"
	// DeliveryPlaneNone is an install with no build cluster and no cell (prod-host, #1912):
	// accounts, tenants, teams and the console's API work, and every route that needs a cell
	// answers 409 NO_DELIVERY_PLANE.
	DeliveryPlaneNone DeliveryPlane = "none"
)

// Delivers reports whether the install builds and delivers apps. Only an explicit
// LOOP_RUNTIME_DELIVERY_PLANE=none turns it off.
func (p DeliveryPlane) Delivers() bool {
	return p != DeliveryPlaneNone
}

// String is the mode as the health routes report it: the zero value is cells.
func (p DeliveryPlane) String() string {
	if p.Delivers() {
		return string(DeliveryPlaneCells)
	}
	return string(DeliveryPlaneNone)
}

// HasDeliveryPlane reports whether the install builds and delivers apps.
func (c Config) HasDeliveryPlane() bool {
	return c.DeliveryPlane.Delivers()
}

// deliveryPlane reads LOOP_RUNTIME_DELIVERY_PLANE: cells when unset, an error for a value
// that is neither cells nor none.
func (l *envLoader) deliveryPlane() DeliveryPlane {
	raw := strings.TrimSpace(os.Getenv(DeliveryPlaneEnv))
	switch DeliveryPlane(raw) {
	case "", DeliveryPlaneCells:
		return DeliveryPlaneCells
	case DeliveryPlaneNone:
		return DeliveryPlaneNone
	}
	l.errs = append(l.errs, fmt.Errorf("%s=%q: want %s, or %s for an install with no build cluster and no cell", DeliveryPlaneEnv, raw, DeliveryPlaneCells, DeliveryPlaneNone))
	return DeliveryPlaneCells
}
