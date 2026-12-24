// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/descriptor"
)

// The descriptor schema refuses a secret named after a variable the platform
// sets on the container, so loopscale validate refuses it before the secrets
// API would. Its list is these names.
func TestTheDescriptorRefusesTheSecretNamesThePlatformSets(t *testing.T) {
	var schema struct {
		Defs struct {
			App struct {
				Properties struct {
					Secrets struct {
						Items struct {
							Not struct {
								Enum []string `json:"enum"`
							} `json:"not"`
						} `json:"items"`
					} `json:"secrets"`
				} `json:"properties"`
			} `json:"app"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(descriptor.SchemaJSON, &schema); err != nil {
		t.Fatal(err)
	}
	got := slices.Sorted(slices.Values(schema.Defs.App.Properties.Secrets.Items.Not.Enum))
	want := slices.Sorted(slices.Values(PlatformEnvNames()))
	if !slices.Equal(got, want) {
		t.Fatalf("the schema refuses the secret names %v, the platform sets %v", got, want)
	}
}
