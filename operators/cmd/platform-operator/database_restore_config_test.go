// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"testing"
	"time"
)

func env(values map[string]string) func(string) string {
	return func(k string) string { return values[k] }
}

func TestDatabaseRestoreConfig_IsOffWithoutAnImage(t *testing.T) {
	cfg, err := databaseRestoreConfig(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Image != "" || cfg.Namespace != "loop-runtime-tenant-databases" || cfg.Timeout != 20*time.Minute {
		t.Errorf("config = %+v", cfg)
	}
}

func TestDatabaseRestoreConfig_ReadsTheChartsEnvironment(t *testing.T) {
	cfg, err := databaseRestoreConfig(env(map[string]string{
		"DATABASE_RESTORE_IMAGE": "registry.example/loop-runtime-ops:v1", "DATABASE_RESTORE_NAMESPACE": "dbs",
		"DATABASE_RESTORE_TIMEOUT": "45m",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Image != "registry.example/loop-runtime-ops:v1" || cfg.Namespace != "dbs" || cfg.Timeout != 45*time.Minute {
		t.Errorf("config = %+v", cfg)
	}
}

func TestDatabaseRestoreConfig_RefusesATimeoutThatIsNotADuration(t *testing.T) {
	if _, err := databaseRestoreConfig(env(map[string]string{"DATABASE_RESTORE_TIMEOUT": "20"})); err == nil {
		t.Error("a timeout without a unit was accepted")
	}
}
