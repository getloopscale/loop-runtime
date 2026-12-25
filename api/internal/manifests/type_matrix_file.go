// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"bytes"
	"encoding/json"
)

// TypeMatrixFile is where the type matrix is written for the operators module, relative to
// this package: operators/internal/typematrix embeds it. TestTypeMatrixFileIsCurrent holds it to
// kindRegistry and objectContracts.
const TypeMatrixFile = "../../../operators/internal/typematrix/type_matrix.json"

//go:generate go run ./gentypematrix

// typeMatrixKind is a kind of the matrix as the file records it.
type typeMatrixKind struct {
	Group      string `json:"group"`
	Kind       string `json:"kind"`
	Resource   string `json:"resource"`
	Version    string `json:"version"`
	Namespaced bool   `json:"namespaced"`
}

// typeMatrixContract is an object contract as the file records it.
type typeMatrixContract struct {
	Group    string       `json:"group"`
	Kind     string       `json:"kind"`
	Producer Producer     `json:"producer"`
	Origin   ObjectOrigin `json:"origin"`
	Apply    ApplyPolicy  `json:"apply"`
	Deletion DeletionRule `json:"deletion"`
	Health   HealthRule   `json:"health"`
}

// TypeMatrixJSON is the type matrix as the operators module reads it: every kind of
// kindRegistry and every contract of objectContracts, in their order, and what the cell
// operator's ClusterRole grants on them (OperatorAccess), as indented JSON.
func TypeMatrixJSON() ([]byte, error) {
	file := struct {
		Kinds          []typeMatrixKind     `json:"kinds"`
		Contracts      []typeMatrixContract `json:"contracts"`
		OperatorAccess []ResourceAccess     `json:"operatorAccess"`
	}{Kinds: []typeMatrixKind{}, Contracts: []typeMatrixContract{}}
	for _, k := range kindRegistry {
		file.Kinds = append(file.Kinds, typeMatrixKind{Group: k.Group, Kind: k.Kind, Resource: k.Resource, Version: k.Version, Namespaced: k.Namespaced})
	}
	for _, c := range objectContracts {
		file.Contracts = append(file.Contracts, typeMatrixContract{Group: c.Group, Kind: c.Kind, Producer: c.Producer, Origin: c.Origin,
			Apply: c.Apply, Deletion: c.Deletion, Health: c.Health})
	}
	access, err := OperatorAccess()
	if err != nil {
		return nil, err
	}
	file.OperatorAccess = access
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(file); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
