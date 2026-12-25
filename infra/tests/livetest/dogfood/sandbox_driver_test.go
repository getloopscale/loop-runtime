// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"slices"
	"testing"
)

func TestEachSandboxDriverNeedsWhatTheJourneyUses(t *testing.T) {
	journey := []string{"exec", "files", "sessions", "pty", "network", "pause"}
	for _, driver := range []string{"container", "firecracker"} {
		got, err := sandboxCapabilitiesFor(driver)
		if err != nil {
			t.Fatalf("%s: %v", driver, err)
		}
		for _, name := range journey {
			if !slices.Contains(got, name) {
				t.Errorf("%s: the journey uses %s and does not check it is supported", driver, name)
			}
		}
	}
	for _, driver := range []string{"", "fake", "docker"} {
		if _, err := sandboxCapabilitiesFor(driver); err == nil {
			t.Errorf("an environment whose sandbox driver is %q was accepted", driver)
		}
	}
}

func TestSandboxImagesFollowTheCapabilitiesContract(t *testing.T) {
	caps := func(images any) map[string]any {
		return map[string]any{"driver": "x", "capabilities": []any{}, "images": images}
	}
	for _, c := range []struct {
		name   string
		driver string
		caps   map[string]any
		want   string // the image a create sends; "" leaves it out
		err    bool
	}{
		{name: "container runs the journey image", driver: "container",
			caps: caps(map[string]any{"supported": true, "allowed": []any{"busybox:latest", sandboxJourneyImage}}), want: sandboxJourneyImage},
		{name: "container with no catalog runs any image", driver: "container",
			caps: caps(map[string]any{"supported": true}), want: sandboxJourneyImage},
		{name: "firecracker boots its root filesystem", driver: "firecracker",
			caps: caps(map[string]any{"supported": false}), want: ""},
		{name: "a service that predates the images block", driver: "container",
			caps: map[string]any{"driver": "container", "capabilities": []any{}}, err: true},
		{name: "supported is not a boolean", driver: "container",
			caps: caps(map[string]any{"supported": "yes"}), err: true},
		{name: "a catalog without the journey image", driver: "container",
			caps: caps(map[string]any{"supported": true, "allowed": []any{"busybox:latest"}}), err: true},
		{name: "firecracker that claims to run images", driver: "firecracker",
			caps: caps(map[string]any{"supported": true}), err: true},
		{name: "container that claims to run none", driver: "container",
			caps: caps(map[string]any{"supported": false}), err: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			images, err := sandboxImagesFrom(c.caps)
			if err == nil {
				err = images.fit(c.driver)
			}
			if c.err {
				if err == nil {
					t.Fatalf("accepted %v under %s", c.caps, c.driver)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			body := images.createBody(map[string]any{"ttl_seconds": 60})
			got, has := body["image"]
			if c.want == "" && has {
				t.Errorf("the create sends image %v to a runtime that runs none", got)
			}
			if c.want != "" && got != c.want {
				t.Errorf("the create sends image %v, want %s", got, c.want)
			}
			if body["ttl_seconds"] != 60 {
				t.Errorf("the create lost the rest of its body: %v", body)
			}
		})
	}
}
