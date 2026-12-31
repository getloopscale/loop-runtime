// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

var pauseShop = ConfigurationRequest{
	TenantID: "t1", ProjectID: "shop", Environment: "production",
	Kind: ports.DeliveryOperationPause, Configuration: []byte(`{"paused":true}`), IdempotencyKey: "k1",
}

func TestTheSameIdempotencyKeyNamesTheSameOperationAndNothingElseDoes(t *testing.T) {
	first, err := configurationOperationID(pauseShop)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := uuid.Parse(first); err != nil {
		t.Fatalf("operation ID %q is not a UUID: %v", first, err)
	}
	again, _ := configurationOperationID(pauseShop)
	if again != first {
		t.Fatalf("the same request named %s, then %s", first, again)
	}
	for name, change := range map[string]func(*ConfigurationRequest){
		"another key":         func(r *ConfigurationRequest) { r.IdempotencyKey = "k2" },
		"another kind":        func(r *ConfigurationRequest) { r.Kind = ports.DeliveryOperationResume },
		"another environment": func(r *ConfigurationRequest) { r.Environment = "staging" },
		"another project":     func(r *ConfigurationRequest) { r.ProjectID = "cart" },
		"another tenant":      func(r *ConfigurationRequest) { r.TenantID = "t2" },
	} {
		r := pauseShop
		change(&r)
		if other, _ := configurationOperationID(r); other == first {
			t.Errorf("%s named the same operation %s", name, first)
		}
	}
	noKey := pauseShop
	noKey.IdempotencyKey = ""
	a, _ := configurationOperationID(noKey)
	b, _ := configurationOperationID(noKey)
	if a == b {
		t.Errorf("two requests with no key named the same operation %s", a)
	}
}

func TestThePauseRuleAnswersAReplayBeforeTheState(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kind  ports.DeliveryOperationKind
		state ports.DeliveryPauseState
		code  string
	}{
		{"a pause of a running environment", ports.DeliveryOperationPause, ports.DeliveryPauseState{}, ""},
		{"a pause of a paused environment", ports.DeliveryOperationPause, ports.DeliveryPauseState{Requested: true, Effective: true}, loopruntimeerrors.ErrEnvironmentAlreadyPaused.Code},
		{"a pause while one is under way", ports.DeliveryOperationPause, ports.DeliveryPauseState{Requested: true}, loopruntimeerrors.ErrEnvironmentAlreadyPaused.Code},
		{"the same pause sent again once it holds", ports.DeliveryOperationPause, ports.DeliveryPauseState{Requested: true, Effective: true, OperationRecorded: true}, ""},
		{"a resume of a paused environment", ports.DeliveryOperationResume, ports.DeliveryPauseState{Requested: true, Effective: true}, ""},
		{"a resume while a pause is under way", ports.DeliveryOperationResume, ports.DeliveryPauseState{Requested: true}, ""},
		{"a resume of a running environment", ports.DeliveryOperationResume, ports.DeliveryPauseState{}, loopruntimeerrors.ErrEnvironmentNotPaused.Code},
		{"a resume while one is under way", ports.DeliveryOperationResume, ports.DeliveryPauseState{Effective: true}, loopruntimeerrors.ErrEnvironmentNotPaused.Code},
		{"the same resume sent again once it holds", ports.DeliveryOperationResume, ports.DeliveryPauseState{OperationRecorded: true}, ""},
		{"a scale of a paused environment", ports.DeliveryOperationScale, ports.DeliveryPauseState{Requested: true, Effective: true}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := admitPauseChange(tc.kind, tc.state)
			if tc.code == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if got := codeOf(t, err); got != tc.code {
				t.Fatalf("got %s, want %s", got, tc.code)
			}
		})
	}
}

func TestAConfigurationRequestRefusesAKindThatCarriesNone(t *testing.T) {
	r := NewOperatorConfiguration(OperatorConfigurationDeps{})
	req := pauseShop
	req.Kind = ports.DeliveryOperationDeploy
	_, err := r.Request(context.Background(), req)
	if !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
		t.Fatalf("got %v, want a refusal wrapping ErrDeliveryInvalidRequest", err)
	}
}

func TestAConfigurationRequestRefusesAConfigurationOfAnotherKind(t *testing.T) {
	r := NewOperatorConfiguration(OperatorConfigurationDeps{})
	req := pauseShop
	req.Configuration = []byte(`{"paused":false}`)
	_, err := r.Request(context.Background(), req)
	if !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
		t.Fatalf("got %v, want a refusal wrapping ErrDeliveryInvalidRequest", err)
	}
}

func TestTheConfigurationDigestNamesTheKindAndTheConfiguration(t *testing.T) {
	a, err := configurationRequestDigest(ports.DeliveryOperationPause, []byte(`{"paused":true}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := configurationRequestDigest(ports.DeliveryOperationResume, []byte(`{"paused":true}`))
	c, _ := configurationRequestDigest(ports.DeliveryOperationPause, []byte(`{"paused":false}`))
	if a == b || a == c || len(a) != 64 {
		t.Fatalf("digests %s, %s, %s: want three different hex SHA-256", a, b, c)
	}
}

// A scale whose floor is 0 is refused on an environment registered for delivery: its cell's
// operator does not serve an app at zero yet (#2027). Every other scale, pause and resume
// passes the rule.
func TestTheScaleRuleRefusesAFloorOfZero(t *testing.T) {
	for configuration, refused := range map[string]bool{
		`{"app":"web","min_replicas":0,"max_replicas":3}`: true,
		`{"app":"web","min_replicas":1,"max_replicas":3}`: false,
		`{"app":"web","replicas":2}`:                      false,
	} {
		err := admitScaleChange(ports.DeliveryOperationScale, []byte(configuration))
		var lre *loopruntimeerrors.LoopRuntimeError
		if refused != (errors.As(err, &lre) && lre.Code == "SCALE_TO_ZERO_UNAVAILABLE") {
			t.Errorf("%s: %v, want refused %v", configuration, err, refused)
		}
	}
	for _, kind := range []ports.DeliveryOperationKind{ports.DeliveryOperationPause, ports.DeliveryOperationResume} {
		configuration, _ := ports.CanonicalPauseConfiguration(kind)
		if err := admitScaleChange(kind, configuration); err != nil {
			t.Errorf("%s: %v, want admitted", kind, err)
		}
	}
}
