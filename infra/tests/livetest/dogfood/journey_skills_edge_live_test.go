// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

package dogfood

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Skills on the app host (getloopscale/loop-runtime#299). A customer's agent reaches loopskills
// under /v1/skills with an API key minted on the console: Traefik asks loop-console's
// forward-skills for the tenant's key and rewrites /v1/skills/<rest> to loopskills' /v1/<rest>.
// So loopskills' POST /v1/skills is /v1/skills/skills here, /v1/skills:retrieve is
// /v1/skills/skills:retrieve, /v1/bundles is /v1/skills/bundles and /v1/operations/{id} is
// /v1/skills/operations/{id}.
//
// The journey validates a payload and sees an invalid one refused, publishes a skill at 1.0.0,
// publishes 1.1.0 over it, points the stable channel at 1.1.0, finds the skill through
// :retrieve, packs it into a bundle that follows stable, deletes the bundle (a second delete
// answers 404 and the list no longer holds it, getloopscale/loop-skills#215) and deletes the
// skill. Writes are long-running operations: the API answers 202 with an operation id and a
// worker applies them. The deleted skill's id stays reserved for a while, so every run uses a
// fresh one.
var _ = Describe("Skills on the app host", Label("live", "dogfood", "skills-edge"), Ordered, func() {
	var (
		ctx      context.Context
		cancel   context.CancelFunc
		env      Env
		browser  *Browser
		keyID    string
		secret   string
		marker   string
		skillID  string
		created  bool
		deleted  bool
		bundleID string
		stable   string
		client   = &http.Client{Timeout: 30 * time.Second}
	)

	// skills sends a request to the public /v1/skills route, with the key when one is given.
	skills := func(method, path, key string, payload any) (int, map[string]any, string) {
		var body io.Reader
		if payload != nil {
			encoded, err := json.Marshal(payload)
			Expect(err).ToNot(HaveOccurred())
			body = bytes.NewReader(encoded)
		}
		req, err := http.NewRequestWithContext(ctx, method, env.AppBaseURL+"/v1/skills"+path, body)
		Expect(err).ToNot(HaveOccurred())
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		Expect(err).ToNot(HaveOccurred(), "%s /v1/skills%s", method, path)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		out := map[string]any{}
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out, string(raw)
	}

	// skillMD is a one-file skill whose description carries the run's marker, so a keyword
	// search for the marker finds this skill and nothing else.
	skillMD := func(version string) string {
		return fmt.Sprintf("---\nname: %s\ndescription: Validation skill %s. Summarizes the release notes of a staging check. Use when a release note needs a summary.\nversion: \"%s\"\n---\n\n# Release note summary\n\nRead the release note and write three bullet points.\n", skillID, marker, version)
	}

	// finish waits for a long-running write to end and requires that it succeeded.
	finish := func(operationID, what string) {
		Expect(operationID).ToNot(BeEmpty(), "%s answered no operation id", what)
		var last map[string]any
		var lastRaw string
		Eventually(func(g Gomega) {
			status, out, raw := skills("GET", "/operations/"+operationID, secret, nil)
			g.Expect(status).To(Equal(200), "GET operation of %s: %s", what, raw)
			g.Expect(out["done"]).To(BeTrue(), "%s is still running: %s", what, raw)
			last, lastRaw = out, raw
		}).WithTimeout(90 * time.Second).WithPolling(2 * time.Second).Should(Succeed())
		Expect(last["state"]).To(Equal("ACTIVE"), "%s ended without success: %s", what, lastRaw)
	}

	// versions maps each published version of the skill to its revision.
	versions := func() map[string]string {
		status, out, raw := skills("GET", "/skills/"+skillID+"/versions", secret, nil)
		Expect(status).To(Equal(200), "GET versions: %s", raw)
		found := map[string]string{}
		list, _ := out["versions"].([]any)
		for _, item := range list {
			v, _ := item.(map[string]any)
			version, _ := v["version"].(string)
			revision, _ := v["revision_id"].(string)
			found[version] = revision
		}
		return found
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 8*time.Minute)
		env = DefaultEnv()
		session, err := LoadSession()
		Expect(err).ToNot(HaveOccurred())
		browser, err = NewBrowser(env, session)
		Expect(err).ToNot(HaveOccurred())

		res, err := browser.Do(ctx, "POST", env.AppBaseURL+"/v1/api-keys", "application/json", map[string]any{
			"name":   "validate-skills-edge",
			"scopes": []string{"skills:read", "skills:write", "skills:publish"},
		}, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(200), "minting the journey's key: %s", string(res.Body))
		keyID, _ = res.JSON()["id"].(string)
		secret, _ = res.JSON()["secret"].(string)
		Expect(secret).ToNot(BeEmpty(), "the minted key carries no secret")

		raw := make([]byte, 6)
		_, err = rand.Read(raw)
		Expect(err).ToNot(HaveOccurred())
		marker = "sk" + hex.EncodeToString(raw)
		skillID = "validate-" + marker
	})

	AfterAll(func() {
		defer cancel()
		// What a failed step left behind.
		if bundleID != "" {
			status, _, raw := skills("DELETE", "/bundles/"+bundleID, secret, nil)
			Expect(status).To(BeElementOf(204, 404), "deleting the bundle at the end: %s", raw)
		}
		if created && !deleted {
			status, out, raw := skills("DELETE", "/skills/"+skillID, secret, nil)
			Expect(status).To(BeElementOf(202, 404), "deleting the skill at the end: %s", raw)
			if status == 202 {
				id, _ := out["operation_id"].(string)
				finish(id, "the delete at the end")
			}
		}
		if keyID != "" {
			res, err := browser.Do(ctx, "DELETE", env.AppBaseURL+"/v1/api-keys/"+keyID, "application/json", nil, false)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.Status).To(BeElementOf(200, 204), "revoking the journey's key")
		}
	})

	It("refuses a call without a key", func() {
		status, _, raw := skills("GET", "/skills", "", nil)
		Expect(status).To(Equal(401), "GET /v1/skills/skills without a key: %s", raw)
	})

	It("validates a skill, and refuses one without a description", func() {
		status, out, raw := skills("POST", "/skills:validate", secret, map[string]any{"skillMd": skillMD("1.0.0")})
		Expect(status).To(Equal(200), "validating a good skill: %s (401 or 403 means the key did not get through)", raw)
		Expect(out["ok"]).To(BeTrue(), "the dry run did not accept the skill: %s", raw)
		Expect(out["name"]).To(Equal(skillID), "the dry run read another name: %s", raw)

		invalid := fmt.Sprintf("---\nname: %s\n---\n\n# No description\n", skillID)
		status, out, raw = skills("POST", "/skills:validate", secret, map[string]any{"skillMd": invalid})
		Expect(status).To(Equal(400), "validating a skill without a description: %s", raw)
		Expect(out["error"]).To(Equal("schema_invalid"), "the refusal has another code: %s", raw)
		Expect(out["field"]).To(Equal("description"), "the refusal does not name the field to fix: %s", raw)
	})

	It("creates the skill at version 1.0.0", func() {
		status, out, raw := skills("POST", "/skills", secret, map[string]any{"skill_id": skillID, "skillMd": skillMD("1.0.0")})
		Expect(status).To(Equal(202), "POST /v1/skills/skills: %s", raw)
		created = true
		id, _ := out["operation_id"].(string)
		finish(id, "the create")

		status, out, raw = skills("GET", "/skills/"+skillID, secret, nil)
		Expect(status).To(Equal(200), "GET the created skill: %s", raw)
		Expect(versions()).To(HaveKey("1.0.0"), "the create published no 1.0.0")
	})

	It("publishes version 1.1.0", func() {
		status, out, raw := skills("PATCH", "/skills/"+skillID+"?updateMask=skillMd", secret, map[string]any{"skillMd": skillMD("1.1.0")})
		Expect(status).To(Equal(202), "PATCH the skill with 1.1.0: %s", raw)
		id, _ := out["operation_id"].(string)
		finish(id, "the update")

		published := versions()
		Expect(published).To(HaveKey("1.0.0"), "1.0.0 is gone after publishing 1.1.0")
		Expect(published).To(HaveKey("1.1.0"), "the update published no 1.1.0")
		Expect(published["1.1.0"]).ToNot(Equal(published["1.0.0"]), "1.1.0 is not a revision of its own")
		stable = published["1.1.0"]
	})

	It("points the stable channel at 1.1.0", func() {
		status, out, raw := skills("PUT", "/skills/"+skillID+"/channels/stable", secret, map[string]any{"revision_id": stable})
		Expect(status).To(Equal(200), "PUT the stable channel: %s", raw)
		Expect(out["revision_id"]).To(Equal(stable), "the channel answered another revision: %s", raw)

		status, out, raw = skills("GET", "/skills/"+skillID+"/channels", secret, nil)
		Expect(status).To(Equal(200), "GET the channels: %s", raw)
		channels := map[string]string{}
		list, _ := out["channels"].([]any)
		for _, item := range list {
			ch, _ := item.(map[string]any)
			name, _ := ch["channel"].(string)
			revision, _ := ch["revision_id"].(string)
			channels[name] = revision
		}
		Expect(channels).To(HaveKeyWithValue("stable", stable), "stable does not serve 1.1.0: %s", raw)
	})

	It("finds the skill through retrieve", func() {
		query := url.Values{"query": {marker}, "topK": {"5"}}.Encode()
		// The worker indexes the skill after the write; a short poll covers it.
		Eventually(func(g Gomega) {
			status, out, raw := skills("GET", "/skills:retrieve?"+query, secret, nil)
			g.Expect(status).To(Equal(200), "GET retrieve: %s", raw)
			var found []string
			list, _ := out["results"].([]any)
			for _, item := range list {
				r, _ := item.(map[string]any)
				if id, ok := r["skill_id"].(string); ok {
					found = append(found, id)
				}
			}
			g.Expect(found).To(ContainElement(skillID), "retrieve did not find the skill by its marker: %s", raw)
			// A search with one leg down answers 200 with worse results; it is a failure here.
			g.Expect(out).ToNot(HaveKey("degraded"), "retrieve ran with a leg down: %s", raw)
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
	})

	It("packs the skill into a bundle that follows stable", func() {
		status, out, raw := skills("POST", "/bundles", secret, map[string]any{"name": "validate " + marker})
		Expect(status).To(Equal(201), "POST /v1/skills/bundles: %s", raw)
		bundleID, _ = out["bundle_id"].(string)
		Expect(bundleID).ToNot(BeEmpty(), "the bundle has no id: %s", raw)

		items := []any{map[string]any{"skill_id": skillID, "channel": "stable"}}
		status, out, raw = skills("PUT", "/bundles/"+bundleID+"/items", secret, map[string]any{"items": items})
		Expect(status).To(Equal(200), "PUT the bundle items: %s", raw)
		Expect(out["items"]).To(BeEquivalentTo(1), "the bundle saved another count of items: %s", raw)

		status, out, raw = skills("GET", "/bundles", secret, nil)
		Expect(status).To(Equal(200), "GET the bundles: %s", raw)
		var held []any
		list, _ := out["bundles"].([]any)
		for _, item := range list {
			b, _ := item.(map[string]any)
			if b["bundle_id"] == bundleID {
				held, _ = b["items"].([]any)
			}
		}
		Expect(held).To(ConsistOf(map[string]any{"skill_id": skillID, "channel": "stable"}),
			"the bundle read back does not hold the skill on stable: %s", raw)
	})

	It("deletes the bundle and the skill", func() {
		status, _, raw := skills("DELETE", "/bundles/"+bundleID, secret, nil)
		Expect(status).To(Equal(204), "DELETE the bundle: %s", raw)
		status, _, raw = skills("DELETE", "/bundles/"+bundleID, secret, nil)
		Expect(status).To(Equal(404), "a second DELETE of the bundle: %s", raw)
		status, out, raw := skills("GET", "/bundles", secret, nil)
		Expect(status).To(Equal(200), "GET the bundles: %s", raw)
		list, _ := out["bundles"].([]any)
		for _, item := range list {
			b, _ := item.(map[string]any)
			Expect(b["bundle_id"]).ToNot(Equal(bundleID), "the deleted bundle is still listed: %s", raw)
		}
		bundleID = ""

		status, out, raw = skills("DELETE", "/skills/"+skillID, secret, nil)
		Expect(status).To(Equal(202), "DELETE the skill: %s", raw)
		id, _ := out["operation_id"].(string)
		finish(id, "the delete")
		deleted = true

		status, _, raw = skills("GET", "/skills/"+skillID, secret, nil)
		Expect(status).To(Equal(404), "the deleted skill is still served: %s", raw)
	})
})
