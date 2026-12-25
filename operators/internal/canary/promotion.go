// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package canary

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
)

// CandidateServiceArg is the argument of a canary's AnalysisTemplate the operator fills when
// it creates the AnalysisRun of a step: the candidate's Service as Traefik names a backend of
// a TraefikService, <namespace>-<service>-<port>@kubernetescrd. The API's renderer writes the
// template with it (api/internal/manifests, canaryAnalysisArg).
const CandidateServiceArg = "traefik-service"

// ErrInvalidPromotion: the steps or the analysis of a promotion are not ones the operator can
// run. Nothing is written for it.
var ErrInvalidPromotion = errors.New("canary: invalid promotion")

// validate checks the promotion's steps: at least two, strictly ascending, from 0 to 100.
func (p Promotion) validate() error {
	if len(p.Steps) < 2 || p.Steps[0] != 0 || p.Steps[len(p.Steps)-1] != 100 {
		return fmt.Errorf("%w: steps %v do not go from 0 to 100", ErrInvalidPromotion, p.Steps)
	}
	for i := 1; i < len(p.Steps); i++ {
		if p.Steps[i] <= p.Steps[i-1] {
			return fmt.Errorf("%w: steps %v are not strictly ascending", ErrInvalidPromotion, p.Steps)
		}
	}
	return nil
}

// stepsKey is the promotion's steps as its identity records them.
func (p Promotion) stepsKey() string {
	parts := make([]string, len(p.Steps))
	for i, s := range p.Steps {
		parts[i] = strconv.FormatInt(s, 10)
	}
	return strings.Join(parts, ",")
}

// CandidateTraefikService is the name Traefik gives the candidate's Service as a backend of the
// weighted object, the value of CandidateServiceArg.
func (p Promotion) CandidateTraefikService() string {
	return fmt.Sprintf("%s-%s-%d@kubernetescrd", p.Namespace, p.Candidate, p.Port)
}

// runSpec is the spec of an AnalysisRun of the promotion: the analysis with the value of
// CandidateServiceArg set. Any other argument must already carry a value or a valueFrom.
func (p Promotion) runSpec() (map[string]any, error) {
	spec := runtime.DeepCopyJSON(p.Analysis)
	args, _, err := unstructured.NestedSlice(spec, "args")
	if err != nil {
		return nil, fmt.Errorf("%w: the analysis's args: %w", ErrInvalidPromotion, err)
	}
	for i, a := range args {
		arg, ok := a.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: argument %d of the analysis is not an object", ErrInvalidPromotion, i)
		}
		name, _ := arg["name"].(string)
		_, value := arg["value"]
		_, valueFrom := arg["valueFrom"]
		switch {
		case name == CandidateServiceArg && !value && !valueFrom:
			arg["value"] = p.CandidateTraefikService()
		case name == CandidateServiceArg:
			return nil, fmt.Errorf("%w: the analysis sets %s itself", ErrInvalidPromotion, CandidateServiceArg)
		case !value && !valueFrom:
			return nil, fmt.Errorf("%w: argument %q of the analysis has no value", ErrInvalidPromotion, name)
		}
	}
	if args != nil {
		spec["args"] = args
	}
	return spec, nil
}

// FromSnapshot is what the canary root named root of s holds for its promotion: the steps, and
// the spec of its AnalysisTemplate as the analysis, nil when the canary has none. The snapshot
// was validated by celldelivery.ParseSnapshot, which allows at most one AnalysisTemplate per
// canary.
func FromSnapshot(s celldelivery.Snapshot, root string) (steps []int64, analysis map[string]any, err error) {
	found := false
	for _, r := range s.Roots {
		if r.Name == root {
			if r.Unit != loopruntimev1.OwnershipUnitCanary {
				return nil, nil, fmt.Errorf("%w: root %s is a %s, not a canary", ErrInvalidPromotion, root, r.Unit)
			}
			steps, found = append([]int64(nil), r.Steps...), true
		}
	}
	if !found {
		return nil, nil, fmt.Errorf("%w: the snapshot has no root %s", ErrInvalidPromotion, root)
	}
	for _, o := range s.Objects {
		if o.Root != root || o.Manifest["kind"] != "AnalysisTemplate" {
			continue
		}
		spec, ok, err := unstructured.NestedMap(o.Manifest, "spec")
		if err != nil || !ok {
			return nil, nil, fmt.Errorf("%w: the AnalysisTemplate of %s has no spec: %v", ErrInvalidPromotion, root, err)
		}
		analysis = spec
	}
	if err := (Promotion{Steps: steps}).validate(); err != nil {
		return nil, nil, err
	}
	return steps, analysis, nil
}
