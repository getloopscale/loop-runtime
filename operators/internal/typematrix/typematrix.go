// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package typematrix is the type matrix of what a release holds on a cell, as the API writes
// it: the kinds the platform knows and what the cell operator does with an object of each kind
// from each producer. The API owns the matrix (api/internal/manifests, kindRegistry and
// objectContracts); go generate there writes type_matrix.json, and a test there fails when the
// file is not current. This package only reads it.
package typematrix

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed type_matrix.json
var typeMatrixJSON []byte

// Kind is a kind the platform knows: its API group, its plural REST resource and the version
// the platform writes.
type Kind struct {
	Group      string `json:"group"`
	Kind       string `json:"kind"`
	Resource   string `json:"resource"`
	Version    string `json:"version"`
	Namespaced bool   `json:"namespaced"`
}

// Origin says who writes, checks and cleans up an object.
type Origin string

const (
	// OriginRenderer: the renderer emits it, and the cell operator applies, checks and
	// deletes it.
	OriginRenderer Origin = "renderer"
	// OriginPlatformController: a platform controller writes it, and the cell operator only
	// reads it.
	OriginPlatformController Origin = "platform-controller"
	// OriginDerived: a controller derives it from another object, and the cell operator
	// never writes it.
	OriginDerived Origin = "derived"
	// OriginOperator: the cell operator creates it as a step of its protocol (a promotion's
	// AnalysisRun), and another controller writes its status.
	OriginOperator Origin = "operator"
)

// Contract is what the cell operator does with an object of one kind from one producer. Apply,
// Deletion and Health carry the API's names (manifests.ApplyPolicy, DeletionRule, HealthRule).
type Contract struct {
	Group    string `json:"group"`
	Kind     string `json:"kind"`
	Producer string `json:"producer"`
	Origin   Origin `json:"origin"`
	Apply    string `json:"apply"`
	Deletion string `json:"deletion"`
	Health   string `json:"health"`
}

// ResourceAccess is what the cell operator's ClusterRole grants on one resource of the
// matrix, across the cell: the least its contracts need (manifests.OperatorAccess). A resource
// of the matrix with no entry is granted nothing.
type ResourceAccess struct {
	Group    string   `json:"group"`
	Resource string   `json:"resource"`
	Verbs    []string `json:"verbs"`
}

// Matrix is the type matrix.
type Matrix struct {
	Kinds          []Kind           `json:"kinds"`
	Contracts      []Contract       `json:"contracts"`
	OperatorAccess []ResourceAccess `json:"operatorAccess"`
}

// Read parses the embedded matrix. It refuses a field this package does not know, so a file the
// API writes with more than this package reads fails here instead of losing it, and a contract
// whose kind the matrix does not register.
func Read() (Matrix, error) {
	var m Matrix
	dec := json.NewDecoder(bytes.NewReader(typeMatrixJSON))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Matrix{}, fmt.Errorf("typematrix: read type_matrix.json: %w", err)
	}
	if len(m.Kinds) == 0 || len(m.Contracts) == 0 {
		return Matrix{}, fmt.Errorf("typematrix: type_matrix.json holds %d kinds and %d contracts; want both", len(m.Kinds), len(m.Contracts))
	}
	for _, c := range m.Contracts {
		if _, ok := m.Kind(c.Group, c.Kind); !ok {
			return Matrix{}, fmt.Errorf("typematrix: the contract of %s from %s names a kind the matrix does not register", groupKind(c.Group, c.Kind), c.Producer)
		}
	}
	for _, a := range m.OperatorAccess {
		if !m.Registers(a.Group, a.Resource) {
			return Matrix{}, fmt.Errorf("typematrix: the operator's access names %s, a resource the matrix does not register", groupKind(a.Group, a.Resource))
		}
	}
	return m, nil
}

// Registers says whether a kind of the matrix is served as resource of group.
func (m Matrix) Registers(group, resource string) bool {
	for _, k := range m.Kinds {
		if k.Group == group && k.Resource == resource {
			return true
		}
	}
	return false
}

// Kind returns the registration of a kind.
func (m Matrix) Kind(group, kind string) (Kind, bool) {
	for _, k := range m.Kinds {
		if k.Group == group && k.Kind == kind {
			return k, true
		}
	}
	return Kind{}, false
}

// ContractsOf returns the contracts of the objects of one origin.
func (m Matrix) ContractsOf(origin Origin) []Contract {
	var out []Contract
	for _, c := range m.Contracts {
		if c.Origin == origin {
			out = append(out, c)
		}
	}
	return out
}

func groupKind(group, kind string) string {
	if group == "" {
		return kind
	}
	return kind + "." + group
}
