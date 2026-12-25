// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

const (
	observationEnvironment = "6f0c4a52-3d4e-4b8f-9a51-0d6f2c1e9a10"
	observationSession     = "5d2e8f1a-3b4c-4d6e-9f0a-1b2c3d4e5f60"
)

func component(name string) ports.DeliveryComponent {
	return ports.DeliveryComponent{Name: name, Role: "server-direct", Epoch: 1, Revision: 2, Generation: 3, State: "Ready", Reason: "Available"}
}

// The components of a status reach the database whole and as the cell named them, or
// not at all: the outbox takes only what the release's status can hold (operators/api/v1,
// ComponentStatus), and the database checks only that they are an array of at most 64.
func TestComponentsOfAStatusAreCheckedBeforeTheDatabase(t *testing.T) {
	got, err := componentsJSON([]ports.DeliveryComponent{component("web"), component("jobs")})
	if err != nil {
		t.Fatalf("two components: %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(got, &decoded); err != nil || len(decoded) != 2 || decoded[0]["name"] != "web" ||
		decoded[1]["generation"] != float64(3) || decoded[0]["reason"] != "Available" {
		t.Fatalf("components stored as %s, %v", got, err)
	}
	if got, err := componentsJSON(nil); err != nil || string(got) != "[]" {
		t.Fatalf("no components stored as %s, %v; want []", got, err)
	}
	with := func(edit func(*ports.DeliveryComponent)) []ports.DeliveryComponent {
		c := component("web")
		edit(&c)
		return []ports.DeliveryComponent{c}
	}
	good := map[string][]ports.DeliveryComponent{
		"a name of 63":    {component(strings.Repeat("a", 63))},
		"a role of 63":    with(func(c *ports.DeliveryComponent) { c.Role = strings.Repeat("r", 63) }),
		"a reason of 128": with(func(c *ports.DeliveryComponent) { c.Reason = "R" + strings.Repeat("a", 127) }),
		"a short reason":  with(func(c *ports.DeliveryComponent) { c.Reason = "A" }),
		"a reason with every character it may hold": with(func(c *ports.DeliveryComponent) { c.Reason = "Rollout_In,Progress:2" }),
	}
	for _, state := range []string{"Ready", "Progressing", "Stalled", "Unknown", "Paused"} {
		good["state "+state] = with(func(c *ports.DeliveryComponent) { c.State = state })
	}
	for name, cs := range good {
		if _, err := componentsJSON(cs); err != nil {
			t.Errorf("components with %s: %v, want them taken", name, err)
		}
	}

	many := make([]ports.DeliveryComponent, maxComponents+1)
	for i := range many {
		many[i] = component(fmt.Sprintf("c%d", i))
	}
	bad := map[string][]ports.DeliveryComponent{
		"above the bound":                many,
		"an empty name":                  {component("")},
		"a repeated name":                {component("web"), component("web")},
		"an empty state":                 {func() ports.DeliveryComponent { c := component("web"); c.State = ""; return c }()},
		"epoch 0":                        {func() ports.DeliveryComponent { c := component("web"); c.Epoch = 0; return c }()},
		"revision 0":                     {func() ports.DeliveryComponent { c := component("web"); c.Revision = 0; return c }()},
		"generation 0":                   {func() ports.DeliveryComponent { c := component("web"); c.Generation = 0; return c }()},
		"a NUL in a name":                {component("w\x00b")},
		"a NUL in a role":                {func() ports.DeliveryComponent { c := component("web"); c.Role = "a\x00"; return c }()},
		"bad UTF-8 state":                {func() ports.DeliveryComponent { c := component("web"); c.State = "\xff"; return c }()},
		"a NUL reason":                   {func() ports.DeliveryComponent { c := component("web"); c.Reason = "\x00"; return c }()},
		"a name of 64":                   {component(strings.Repeat("a", 64))},
		"an uppercase name":              {component("Web")},
		"a name ending in a dash":        {component("web-")},
		"an empty role":                  with(func(c *ports.DeliveryComponent) { c.Role = "" }),
		"a role of 64":                   with(func(c *ports.DeliveryComponent) { c.Role = strings.Repeat("r", 64) }),
		"a role with a dot":              with(func(c *ports.DeliveryComponent) { c.Role = "server.direct" }),
		"an unknown state":               with(func(c *ports.DeliveryComponent) { c.State = "Done" }),
		"an empty reason":                with(func(c *ports.DeliveryComponent) { c.Reason = "" }),
		"a reason of 129":                with(func(c *ports.DeliveryComponent) { c.Reason = "R" + strings.Repeat("a", 128) }),
		"a reason with a space":          with(func(c *ports.DeliveryComponent) { c.Reason = "Not ready" }),
		"a reason starting with a digit": with(func(c *ports.DeliveryComponent) { c.Reason = "1Ready" }),
		"a reason ending in a colon":     with(func(c *ports.DeliveryComponent) { c.Reason = "Ready:" }),
	}
	for name, cs := range bad {
		if _, err := componentsJSON(cs); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
			t.Errorf("components with %s: %v, want ErrDeliveryInvalidRequest", name, err)
		}
	}
}

// A report, or a status, the outbox cannot take is refused as invalid before it reaches
// the database.
func TestObservationRequestsAreCheckedBeforeTheDatabase(t *testing.T) {
	o := &PostgresDeliveryOutbox{}
	ctx := context.Background()
	for name, r := range map[string]ports.CellReport{
		"no session":      {CellID: "cell-0", ReportSeq: 1},
		"no cell":         {SessionID: observationSession, ReportSeq: 1},
		"report 0":        {CellID: "cell-0", SessionID: observationSession},
		"a NUL in a cell": {CellID: "cell\x00", SessionID: observationSession, ReportSeq: 1},
	} {
		if _, err := o.ObserveCell(ctx, r); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
			t.Errorf("observation with %s: %v, want ErrDeliveryInvalidRequest", name, err)
		}
	}
	unavailable := ports.DeliveryStatus{CellID: "cell-0", EnvironmentUID: observationEnvironment, SessionID: observationSession,
		ReportSeq: 1, UnavailableReason: ports.DeliveryObservationReadFailed}
	full := ports.DeliveryStatus{CellID: "cell-0", EnvironmentUID: observationEnvironment, SessionID: observationSession, ReportSeq: 1,
		Version: 1, ResourceUID: "uid-1", PlacementEpoch: 1, Revision: 1, Generation: 1,
		SnapshotDigest: "ab0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd"}
	for name, mutate := range map[string]func(*ports.DeliveryStatus, *ports.DeliveryStatus){
		"no session":      func(u, f *ports.DeliveryStatus) { u.SessionID, f.SessionID = "", "" },
		"report 0":        func(u, f *ports.DeliveryStatus) { u.ReportSeq, f.ReportSeq = 0, 0 },
		"no environment":  func(u, f *ports.DeliveryStatus) { u.EnvironmentUID, f.EnvironmentUID = "", "" },
		"no cell":         func(u, f *ports.DeliveryStatus) { u.CellID, f.CellID = "", "" },
		"a NUL in a cell": func(u, f *ports.DeliveryStatus) { u.CellID, f.CellID = "c\x00", "c\x00" },
	} {
		u, f := unavailable, full
		mutate(&u, &f)
		if _, err := o.ReportStatus(ctx, u); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
			t.Errorf("unavailable status with %s: %v, want ErrDeliveryInvalidRequest", name, err)
		}
		if _, err := o.ReportStatus(ctx, f); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
			t.Errorf("status with %s: %v, want ErrDeliveryInvalidRequest", name, err)
		}
	}
	u := unavailable
	u.UnavailableReason = "GONE"
	if _, err := o.ReportStatus(ctx, u); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
		t.Errorf("unavailable status with an unknown reason: %v, want ErrDeliveryInvalidRequest", err)
	}
	f := full
	f.Components = []ports.DeliveryComponent{component("")}
	if _, err := o.ReportStatus(ctx, f); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
		t.Errorf("status with a component without a name: %v, want ErrDeliveryInvalidRequest", err)
	}
}
