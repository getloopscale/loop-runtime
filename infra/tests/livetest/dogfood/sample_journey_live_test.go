// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

package dogfood

import (
	"context"

	. "github.com/onsi/gomega"
)

// sampleJourney is what the journeys on the `sample` project start from: the staging
// environment, the validation token, an engine client and the fixture, with `sample`
// connected to the fixture and a release of it live (EnsureSample).
type sampleJourney struct {
	env     Env
	jwt     string
	engine  *Engine
	fixture Fixture
	conn    Connection
}

// startSampleJourney checks staging's health and leaves `sample` ready. Its ctx must
// leave room for a first deploy of the fixture (sampleDeployBudget).
func startSampleJourney(ctx context.Context) sampleJourney {
	var s sampleJourney
	var err error
	s.env = DefaultEnv()
	s.jwt, err = LoadJWT(s.env)
	Expect(err).ToNot(HaveOccurred(), "JWT seed required")
	Expect(HealthcheckCloud(ctx, s.env)).To(Succeed(), "deep health prereq")
	s.fixture, err = LoadFixture()
	Expect(err).ToNot(HaveOccurred(), "the fixture repository")
	s.engine = NewEngine(s.env, s.jwt)
	s.conn, err = s.engine.EnsureSample(ctx, s.fixture)
	Expect(err).ToNot(HaveOccurred(), "sample connected to the fixture with a release live")
	return s
}
