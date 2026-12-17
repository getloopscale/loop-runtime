// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package imagecheck

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/getloopscale/loop-runtime/pkg/enforcement"
)

// planCaps answers CheckValue like the PlanLimiter over plan_limits: the tenant's plan and
// a hard cap per metric, a requested value above the cap is denied.
type planCaps struct {
	plan  string
	caps  map[string]int
	err   error
	asked []int
}

func (p *planCaps) CheckValue(_ context.Context, _ string, metric string, requested int) (enforcement.LimitResult, error) {
	p.asked = append(p.asked, requested)
	if p.err != nil {
		return enforcement.LimitResult{}, p.err
	}
	limit := p.caps[metric]
	return enforcement.LimitResult{Allowed: limit > 0 && requested <= limit, Plan: p.plan, Metric: metric, Current: requested, Limit: limit}, nil
}

const capRegistryURL = "123456789012.dkr.ecr.us-east-1.amazonaws.com/loop-runtime-tenants"

func pushedImage(t *testing.T, imageBytes int64) *registryDouble {
	t.Helper()
	return &registryDouble{repo: sizeRepo, images: map[string]storedImage{
		"sha256:index":       {mediaType: ociIndex, body: buildkitIndex(t, "sha256:image", "sha256:attestation")},
		"sha256:image":       {mediaType: ociManifest, size: aws.Int64(imageBytes)},
		"sha256:attestation": {mediaType: ociManifest, size: aws.Int64(4096)},
	}}
}

func TestSizeCapLetsAnImageUnderTheCapThrough(t *testing.T) {
	registry := pushedImage(t, 900<<20)
	limits := &planCaps{plan: "starter", caps: map[string]int{ImageSizeMetric: 1024}}
	sizeCap := &SizeCap{Registry: ECR{API: registry}, Limits: limits, RegistryURL: capRegistryURL}

	refusal, err := sizeCap.Check(context.Background(), "tn-1", "shop", "api", "sha256:index")

	if err != nil || refusal != "" {
		t.Fatalf("Check = %q, %v; want the image let through", refusal, err)
	}
	if len(registry.deleted) != 0 {
		t.Errorf("deleted %v; an image under the cap stays", registry.deleted)
	}
	if len(limits.asked) != 1 || limits.asked[0] != 900 {
		t.Errorf("asked the plan for %v MiB, want [900]", limits.asked)
	}
}

// A size is rounded up to the next MiB: 1 byte over the cap is over the cap.
func TestSizeCapRoundsAPartialMiBUp(t *testing.T) {
	registry := pushedImage(t, 1024<<20+1)
	limits := &planCaps{plan: "starter", caps: map[string]int{ImageSizeMetric: 1024}}
	sizeCap := &SizeCap{Registry: ECR{API: registry}, Limits: limits, RegistryURL: capRegistryURL}

	refusal, err := sizeCap.Check(context.Background(), "tn-1", "shop", "api", "sha256:index")

	if err != nil || refusal == "" {
		t.Fatalf("Check = %q, %v; want a refusal one byte over the cap", refusal, err)
	}
}

// Over the cap, the refusal gives the image's size, the cap and the plan by its product
// name (starter is Hobby), and says what to do; the image the build pushed is deleted, index, image and attestation.
func TestSizeCapRefusesAndDeletesAnImageOverTheCap(t *testing.T) {
	registry := pushedImage(t, 1126<<20)
	limits := &planCaps{plan: "starter", caps: map[string]int{ImageSizeMetric: 1024}}
	sizeCap := &SizeCap{Registry: ECR{API: registry}, Limits: limits, RegistryURL: capRegistryURL, UpgradeURL: "https://app.example.test/billing"}

	refusal, err := sizeCap.Check(context.Background(), "tn-1", "shop", "api", "sha256:index")

	if err != nil {
		t.Fatalf("Check error = %v", err)
	}
	for _, want := range []string{`"api"`, "1.10 GiB", "1.00 GiB", "Hobby", "https://app.example.test/billing"} {
		if !strings.Contains(refusal, want) {
			t.Errorf("refusal %q does not name %s", refusal, want)
		}
	}
	if len(registry.images) != 0 {
		t.Errorf("the registry still holds %v; the oversized push must be deleted", registry.images)
	}
}

// A plan that cannot be read is an error and deletes nothing: the build fails without
// guessing a cap.
func TestSizeCapFailsWhenThePlanCannotBeRead(t *testing.T) {
	registry := pushedImage(t, 10<<30)
	limits := &planCaps{err: errors.New("plan limits cannot be verified right now")}
	sizeCap := &SizeCap{Registry: ECR{API: registry}, Limits: limits, RegistryURL: capRegistryURL}

	refusal, err := sizeCap.Check(context.Background(), "tn-1", "shop", "api", "sha256:index")

	if err == nil || refusal != "" {
		t.Fatalf("Check = %q, %v; want an error and no refusal", refusal, err)
	}
	if len(registry.deleted) != 0 {
		t.Errorf("deleted %v without a cap to compare with", registry.deleted)
	}
}

// An image the registry cannot measure is an error: the build fails rather than ship an
// image of unknown size.
func TestSizeCapFailsWhenTheImageCannotBeMeasured(t *testing.T) {
	registry := &registryDouble{repo: sizeRepo, err: errors.New("connection refused")}
	limits := &planCaps{plan: "pro", caps: map[string]int{ImageSizeMetric: 4096}}
	sizeCap := &SizeCap{Registry: ECR{API: registry}, Limits: limits, RegistryURL: capRegistryURL}

	if refusal, err := sizeCap.Check(context.Background(), "tn-1", "shop", "api", "sha256:index"); err == nil || refusal != "" {
		t.Fatalf("Check = %q, %v; want an error", refusal, err)
	}
	if len(limits.asked) != 0 {
		t.Errorf("asked the plan for %v without a size", limits.asked)
	}
}

// A delete that fails keeps the refusal, so the build still fails, and reports the error.
func TestSizeCapRefusesEvenWhenTheDeleteFails(t *testing.T) {
	registry := pushedImage(t, 2<<30)
	limits := &planCaps{plan: "starter", caps: map[string]int{ImageSizeMetric: 1024}}
	sizeCap := &SizeCap{Registry: ECR{API: &deleteFails{registry}}, Limits: limits, RegistryURL: capRegistryURL}

	refusal, err := sizeCap.Check(context.Background(), "tn-1", "shop", "api", "sha256:index")

	if refusal == "" || err == nil {
		t.Fatalf("Check = %q, %v; want the refusal and the delete error", refusal, err)
	}
}
