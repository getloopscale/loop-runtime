// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package servicetest gives a test the address of a service it needs, a PostgreSQL role or
// Gitea, read from the environment.
//
// A CI job that provides a service lists it in LOOP_RUNTIME_TEST_SERVICES, and there a test
// whose address is missing fails: a job that starts PostgreSQL and then runs the database
// tests cannot pass with them skipped. Anywhere else, on a laptop or in a job without the
// service, the test is skipped with a message that says how to run it. This is the only
// place a test of the api or pkg modules may skip
// (infra/tests/unit/test_skips_test.go), and every package that calls it runs in a CI step
// that lists the service.
package servicetest

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// ServicesEnv names the variable a CI job sets to the services it provides, comma separated.
const ServicesEnv = "LOOP_RUNTIME_TEST_SERVICES"

// Service is a service a test can need.
type Service string

const (
	// Postgres is a PostgreSQL database with the migrations applied and the roles of
	// api/internal/db/testdata/test-roles.sql.
	Postgres Service = "postgres"
	// Gitea is a Gitea server with an organization the token can write to.
	Gitea Service = "gitea"
)

// Provided reports whether the job lists service in LOOP_RUNTIME_TEST_SERVICES.
func Provided(service Service) bool {
	return slices.Contains(strings.Split(os.Getenv(ServicesEnv), ","), string(service))
}

// Address returns the value of envVar, the address of service. When it is unset, the test
// fails if the job provides service, and is skipped otherwise.
func Address(t testing.TB, service Service, envVar string) string {
	t.Helper()
	if v := os.Getenv(envVar); v != "" {
		return v
	}
	if Provided(service) {
		t.Fatalf("%s lists %s, but %s is unset: this test would not run", ServicesEnv, service, envVar)
	}
	t.Skipf("needs %s: set %s (ci.yml runs it with %s=%s)", service, envVar, ServicesEnv, service)
	return ""
}
