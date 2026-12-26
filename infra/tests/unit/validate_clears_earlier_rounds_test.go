// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Preprod is not rebuilt between validation rounds, as staging is every morning. On
// 2026-12-19 a round started from the `sample` project the round before had left with a
// failed first deploy, and the nine `sample` journeys failed on it before they ran (#894).
// So before any journey the validation removes every project its identities hold, the
// fixture's `sample` included.

// earlierRounds is a cloud whose identities hold the projects of an earlier round. It
// answers the project list and deletes; failDelete names a project whose delete fails.
// With async, a delete answers 202 with a deletion, as the API does since #1011: the
// project stays listed until its deletion was read twice, and with neverFinish it stays
// listed for good, its deletion retrying a step.
type earlierRounds struct {
	mu          sync.Mutex
	projects    map[string][]string // by bearer token
	requests    []string
	failDelete  string
	async       bool
	neverFinish bool
	deletions   map[string]*pendingDeletion // by id
}

type pendingDeletion struct {
	token, project string
	reads          int
}

func (c *earlierRounds) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	c.requests = append(c.requests, r.Method+" "+r.URL.Path+" "+token)
	if id, ok := strings.CutPrefix(r.URL.Path, "/engine/api/v1/project-deletions/"); ok && r.Method == http.MethodGet {
		c.readDeletion(w, id)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/engine/api/v1/projects")
	switch {
	case r.Method == http.MethodGet && path == "":
		list := []map[string]string{}
		for _, name := range c.projects[token] {
			list = append(list, map[string]string{"name": name})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"projects": list, "total": len(list)})
	case r.Method == http.MethodDelete && strings.HasSuffix(path, "/connect"):
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete:
		name := strings.TrimPrefix(path, "/")
		if name == c.failDelete {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"delete incomplete"}`))
			return
		}
		i := slices.Index(c.projects[token], name)
		if i < 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if c.async {
			id := "del-" + name
			if c.deletions == nil {
				c.deletions = map[string]*pendingDeletion{}
			}
			c.deletions[id] = &pendingDeletion{token: token, project: name}
			w.Header().Set("Location", "/api/v1/project-deletions/"+id)
			w.WriteHeader(http.StatusAccepted)
			_, _ = fmt.Fprintf(w, `{"id":%q,"state":"pending","step":"","attempts":0,"status_url":"/api/v1/project-deletions/%s"}`, id, id)
			return
		}
		c.projects[token] = slices.Delete(c.projects[token], i, i+1)
		_, _ = w.Write([]byte(`{}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// readDeletion answers GET /api/v1/project-deletions/{id}. The second read finds the
// deletion done and the project gone, unless neverFinish holds it on a failing step.
func (c *earlierRounds) readDeletion(w http.ResponseWriter, id string) {
	d, ok := c.deletions[id]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	d.reads++
	state, step, lastError := "running", "remove-gitops-paths", ""
	if c.neverFinish {
		lastError = "argo cd of cell-1 did not answer"
	} else if d.reads >= 2 {
		state, step = "deleted", ""
		if i := slices.Index(c.projects[d.token], d.project); i >= 0 {
			c.projects[d.token] = slices.Delete(c.projects[d.token], i, i+1)
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": id, "state": state, "step": step, "attempts": d.reads, "last_error": lastError,
		"status_url": "/api/v1/project-deletions/" + id,
	})
}

// withEarlierRounds points the harness at a cloud whose identities hold projects of an
// earlier round, and gives every identity of the groups a token.
func withEarlierRounds(t *testing.T, h *validateHarness) *earlierRounds {
	t.Helper()
	cloud := &earlierRounds{projects: map[string][]string{
		"seeded-token":    {"app-lifecycle-a1b2"},
		"token-of-sample": {"sample"},
		"token-of-pair":   {"gitops-pair-a", "gitops-pair-b"},
		"token-of-cli":    {"cli-validate"},
	}}
	server := httptest.NewServer(cloud)
	t.Cleanup(server.Close)
	h.extraEnv = append(h.extraEnv, "LOOP_RUNTIME_DOGFOOD_CLOUD_URL="+server.URL, "VALIDATE_CLEAR_CMD=clear_earlier_rounds",
		"VALIDATE_PROJECT_DELETION_POLL_SECONDS=0", "VALIDATE_PROJECT_DELETION_WAIT_SECONDS=3")
	for _, name := range []string{"sample", "cli", "mcp", "webhooks", "pair", "probe", "cells", "rollback"} {
		dir := filepath.Join(h.state, "validate", "identities", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "jwt"), []byte("token-of-"+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return cloud
}

func TestValidateDeletesEveryProjectAnEarlierRoundLeftBeforeTheJourneys(t *testing.T) {
	h := newValidateHarness(t)
	cloud := withEarlierRounds(t, h)

	out, err := h.validate(validatedSHA)

	if err != nil {
		t.Fatalf("validate failed: %v\n%s\nlog:\n%s", err, out, h.log())
	}
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	for token, left := range cloud.projects {
		if len(left) > 0 {
			t.Errorf("the identity of %s still holds %v", token, left)
		}
	}
	got := strings.Join(cloud.requests, "\n")
	disconnect := strings.Index(got, "DELETE /engine/api/v1/projects/sample/connect token-of-sample")
	remove := strings.Index(got, "DELETE /engine/api/v1/projects/sample token-of-sample")
	if disconnect < 0 || remove < 0 || disconnect > remove {
		t.Errorf("the fixture's sample is not disconnected and then deleted; requests:\n%s", got)
	}
	log := h.log()
	deleted, suite := strings.Index(log, "deleted the project gitops-pair-b of identity pair"), strings.Index(log, "jwt=seeded-token")
	if deleted < 0 || suite < 0 || deleted > suite {
		t.Errorf("the projects of the earlier round are not deleted before the suite; log:\n%s", log)
	}
}

func TestValidateStartsNoJourneyWhenAProjectOfAnEarlierRoundCannotBeDeleted(t *testing.T) {
	h := newValidateHarness(t)
	cloud := withEarlierRounds(t, h)
	cloud.failDelete = "gitops-pair-b"

	out, err := h.validate(validatedSHA)

	if err == nil {
		t.Fatalf("a failed delete exited 0\n%s", out)
	}
	if got := strings.Join(h.validateStatuses(), ","); got != "staging/validate=pending,staging/validate=failure" {
		t.Errorf("statuses %s, want pending then failure", got)
	}
	log := h.log()
	if strings.Contains(log, "jwt=seeded-token") {
		t.Errorf("the suite ran over the earlier round's projects; log:\n%s", log)
	}
	for _, want := range []string{"gitops-pair-b", "identity pair", "HTTP 500"} {
		if !strings.Contains(log, want) {
			t.Errorf("the failure does not name %q; log:\n%s", want, log)
		}
	}
}

// Since #1011 the API deletes a project in the background and answers 202. The clean-up
// follows each deletion until it says deleted, so the journeys start from no project.
func TestValidateWaitsForTheDeletionsOfAnEarlierRoundBeforeTheJourneys(t *testing.T) {
	h := newValidateHarness(t)
	cloud := withEarlierRounds(t, h)
	cloud.async = true

	out, err := h.validate(validatedSHA)

	if err != nil {
		t.Fatalf("validate failed on deletions the API runs in the background: %v\n%s\nlog:\n%s", err, out, h.log())
	}
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	for token, left := range cloud.projects {
		if len(left) > 0 {
			t.Errorf("the identity of %s still holds %v", token, left)
		}
	}
	log := h.log()
	deleted, suite := strings.Index(log, "deleted the project gitops-pair-b of identity pair"), strings.Index(log, "jwt=seeded-token")
	if deleted < 0 || suite < 0 || deleted > suite {
		t.Errorf("the deletions do not finish before the suite; log:\n%s", log)
	}
}

// A deletion that does not finish in VALIDATE_PROJECT_DELETION_WAIT_SECONDS fails the round
// before any journey, naming the project, the step and the error the server retries.
func TestValidateStartsNoJourneyWhenADeletionOfAnEarlierRoundDoesNotFinish(t *testing.T) {
	h := newValidateHarness(t)
	cloud := withEarlierRounds(t, h)
	cloud.async = true
	cloud.neverFinish = true

	out, err := h.validate(validatedSHA)

	if err == nil {
		t.Fatalf("a deletion that never finished exited 0\n%s", out)
	}
	log := h.log()
	if strings.Contains(log, "jwt=seeded-token") {
		t.Errorf("the suite ran over the earlier round's projects; log:\n%s", log)
	}
	for _, want := range []string{"did not finish", "remove-gitops-paths", "argo cd of cell-1 did not answer", "/api/v1/project-deletions/del-"} {
		if !strings.Contains(log, want) {
			t.Errorf("the failure does not name %q; log:\n%s", want, log)
		}
	}
}
