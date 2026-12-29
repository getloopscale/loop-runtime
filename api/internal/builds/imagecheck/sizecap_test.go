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

// pushedImage is what a build leaves in the tenant repository: BuildKit's index with the
// image and its provenance attestation, and the cosign signature (cosign v2 pushes it
// under the tag sha256-<hex>.sig of the signed digest).
func pushedImage(t *testing.T, imageBytes int64) *registryDouble {
	t.Helper()
	return &registryDouble{repo: sizeRepo, images: map[string]storedImage{
		"sha256:index":       {mediaType: ociIndex, body: buildkitIndex(t, "sha256:image", "sha256:attestation")},
		"sha256:image":       {mediaType: ociManifest, size: aws.Int64(imageBytes)},
		"sha256:attestation": {mediaType: ociManifest, size: aws.Int64(4096)},
		"sha256:signature":   {mediaType: ociManifest, size: aws.Int64(512)},
	}, tags: map[string]string{"sha256-index.sig": "sha256:signature"}}
}

func TestSizeCapLetsAnImageUnderTheCapThrough(t *testing.T) {
	registry := pushedImage(t, 900<<20)
	limits := &planCaps{plan: "starter", caps: map[string]int{ImageSizeMetric: 1024}}
	sizeCap := &SizeCap{RegistryFor: tenantECR(t, "tn-1", registry), Limits: limits, RegistryURL: capRegistryURL}

	refusal, err := sizeCap.Check(context.Background(), "tn-1", "proj-0a1b2c3d", "api", "sha256:index", false)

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
	sizeCap := &SizeCap{RegistryFor: tenantECR(t, "tn-1", registry), Limits: limits, RegistryURL: capRegistryURL}

	refusal, err := sizeCap.Check(context.Background(), "tn-1", "proj-0a1b2c3d", "api", "sha256:index", false)

	if err != nil || refusal == "" {
		t.Fatalf("Check = %q, %v; want a refusal one byte over the cap", refusal, err)
	}
}

// Over the cap, the refusal gives the image's size, the cap and the plan by its product
// name (starter is Hobby), and says what to do; the image the build pushed is deleted, index, image and attestation.
func TestSizeCapRefusesAndDeletesAnImageOverTheCap(t *testing.T) {
	registry := pushedImage(t, 1126<<20)
	limits := &planCaps{plan: "starter", caps: map[string]int{ImageSizeMetric: 1024}}
	registry.images["sha256:sbom"] = storedImage{mediaType: ociManifest, size: aws.Int64(512)}
	registry.tags["sha256-index.att"] = "sha256:sbom"
	sizeCap := &SizeCap{RegistryFor: tenantECR(t, "tn-1", registry), Limits: limits, RegistryURL: capRegistryURL, UpgradeURL: "https://app.example.test/billing"}

	refusal, err := sizeCap.Check(context.Background(), "tn-1", "proj-0a1b2c3d", "api", "sha256:index", false)

	if err != nil {
		t.Fatalf("Check error = %v", err)
	}
	for _, want := range []string{`"api"`, "1.10 GiB", "1.00 GiB", "Hobby", "https://app.example.test/billing"} {
		if !strings.Contains(refusal, want) {
			t.Errorf("refusal %q does not name %s", refusal, want)
		}
	}
	if len(registry.images) != 0 || len(registry.tags) != 0 {
		t.Errorf("the registry still holds %v (tags %v); a refused image leaves nothing behind, its signature and attestation included", registry.images, registry.tags)
	}
}

// A plan that cannot be read is an error and deletes nothing: the build fails without
// guessing a cap.
func TestSizeCapFailsWhenThePlanCannotBeRead(t *testing.T) {
	registry := pushedImage(t, 10<<30)
	limits := &planCaps{err: errors.New("plan limits cannot be verified right now")}
	sizeCap := &SizeCap{RegistryFor: tenantECR(t, "tn-1", registry), Limits: limits, RegistryURL: capRegistryURL}

	refusal, err := sizeCap.Check(context.Background(), "tn-1", "proj-0a1b2c3d", "api", "sha256:index", false)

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
	sizeCap := &SizeCap{RegistryFor: tenantECR(t, "tn-1", registry), Limits: limits, RegistryURL: capRegistryURL}

	if refusal, err := sizeCap.Check(context.Background(), "tn-1", "proj-0a1b2c3d", "api", "sha256:index", false); err == nil || refusal != "" {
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
	sizeCap := &SizeCap{RegistryFor: tenantECR(t, "tn-1", &deleteFails{registry}), Limits: limits, RegistryURL: capRegistryURL}

	refusal, err := sizeCap.Check(context.Background(), "tn-1", "proj-0a1b2c3d", "api", "sha256:index", false)

	if refusal == "" || err == nil {
		t.Fatalf("Check = %q, %v; want the refusal and the delete error", refusal, err)
	}
}

// A refused image without an SBOM attestation (attest off) is still deleted whole.
func TestSizeCapDeletesARefusedImageWithoutAnAttestation(t *testing.T) {
	registry := pushedImage(t, 2<<30)
	limits := &planCaps{plan: "starter", caps: map[string]int{ImageSizeMetric: 1024}}
	sizeCap := &SizeCap{RegistryFor: tenantECR(t, "tn-1", registry), Limits: limits, RegistryURL: capRegistryURL}

	refusal, err := sizeCap.Check(context.Background(), "tn-1", "proj-0a1b2c3d", "api", "sha256:index", false)

	if err != nil || refusal == "" {
		t.Fatalf("Check = %q, %v; want a refusal and no error", refusal, err)
	}
	if len(registry.images) != 0 || len(registry.tags) != 0 {
		t.Errorf("the registry still holds %v (tags %v)", registry.images, registry.tags)
	}
}

// A reused image is held to the cap too: a tenant that moved to a smaller plan cannot
// release an image over the new cap by building the same commit again. A release may
// already run it, so it is refused and not deleted.
func TestSizeCapRefusesAReusedImageOverTheCapWithoutDeletingIt(t *testing.T) {
	registry := pushedImage(t, 2<<30)
	limits := &planCaps{plan: "starter", caps: map[string]int{ImageSizeMetric: 1024}}
	sizeCap := &SizeCap{RegistryFor: tenantECR(t, "tn-1", registry), Limits: limits, RegistryURL: capRegistryURL}

	refusal, err := sizeCap.Check(context.Background(), "tn-1", "proj-0a1b2c3d", "api", "sha256:index", true)

	if err != nil || refusal == "" {
		t.Fatalf("Check = %q, %v; want a refusal", refusal, err)
	}
	if !strings.Contains(refusal, "earlier build") {
		t.Errorf("refusal %q does not say the image is reused from an earlier build", refusal)
	}
	if len(registry.deleted) != 0 {
		t.Errorf("deleted %v; a reused image may run in a release", registry.deleted)
	}
}
