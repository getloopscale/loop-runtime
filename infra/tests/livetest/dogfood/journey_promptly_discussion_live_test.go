// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

package dogfood

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The prompt discussion and label protection, from the console's dashboard. The console calls
// loopprompt with a key it mints for the signed-in person. When that key named only the team,
// loopprompt capped its role at member: no one could protect a label, which requires admin, and
// every comment was saved with no author (getloopscale/loop-prompt#73, getloopscale/loop-prompt#74).
// The validation identity owns its team, so here it protects a label of its own and comments a
// revision, and the comment carries its Kratos identity. The protection is removed at the end; the
// prompt stays, under one fixed name, until the next rebuild of staging empties loopprompt.
var _ = Describe("Prompt discussion and label protection on the dashboard", Label("live", "dogfood", "promptly-discussion"), Ordered, func() {
	const (
		promptName = "validate-discussion"
		label      = "validate-protected"
	)
	var (
		ctx       context.Context
		cancel    context.CancelFunc
		env       Env
		browser   *Browser
		identity  string
		version   int
		protected bool
	)

	dashboard := func(path string) string { return env.AppBaseURL + "/v1/dashboard/promptly" + path }
	labelPath := "/labels/" + url.PathEscape(label) + "/protection"

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Minute)
		env = DefaultEnv()
		session, err := LoadSession()
		Expect(err).ToNot(HaveOccurred())
		browser, err = NewBrowser(env, session)
		Expect(err).ToNot(HaveOccurred())

		whoami, err := browser.Do(ctx, "GET", env.AuthBaseURL+"/sessions/whoami", "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(whoami.Status).To(Equal(200), "whoami with the validation session: %s", string(whoami.Body))
		person, _ := whoami.JSON()["identity"].(map[string]any)
		identity, _ = person["id"].(string)
		Expect(identity).ToNot(BeEmpty(), "whoami carries no identity id")

		created, err := browser.Do(ctx, "POST", dashboard("/prompts"), "application/json", map[string]any{
			"name":    promptName,
			"content": "Answer in one sentence: {{question}}",
		}, false)
		Expect(err).ToNot(HaveOccurred())
		// The console's BFF answers every write it forwards with 200 (loop-console
		// internal/routes/promptly_dashboard.go, proxy), whatever status loopprompt gave.
		Expect(created.Status).To(Equal(200), "creating a revision of %s: %s", promptName, string(created.Body))
		v, ok := created.JSON()["version"].(float64)
		Expect(ok).To(BeTrue(), "the created revision carries no version: %s", string(created.Body))
		version = int(v)
	})

	AfterAll(func() {
		defer cancel()
		if protected {
			res, err := browser.Do(ctx, "DELETE", dashboard(labelPath), "application/json", nil, false)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.Status).To(Equal(200), "removing the protection of %s: %s", label, string(res.Body))
		}
	})

	It("lets the team's owner protect a label (getloopscale/loop-prompt#73)", func() {
		res, err := browser.Do(ctx, "PUT", dashboard(labelPath), "application/json", map[string]any{"minRole": "admin"}, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(200), "PUT %s as the team's owner: %s (403 forbidden_role means the key lost the person's role)", labelPath, string(res.Body))
		protected = true

		read, err := browser.Do(ctx, "GET", dashboard(labelPath), "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(read.Status).To(Equal(200), "GET %s: %s", labelPath, string(read.Body))
		Expect(read.JSON()["minRole"]).To(Equal("admin"))
	})

	It("saves a comment with the person who wrote it (getloopscale/loop-prompt#74)", func() {
		comments := dashboard(fmt.Sprintf("/prompts/%s/revisions/%s/comments", url.PathEscape(promptName), strconv.Itoa(version)))
		body := fmt.Sprintf("validate %d", time.Now().UnixNano())
		res, err := browser.Do(ctx, "POST", comments, "application/json", map[string]any{"body": body}, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(200), "commenting revision %d: %s", version, string(res.Body))

		list, err := browser.Do(ctx, "GET", comments, "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(list.Status).To(Equal(200), "listing the comments of revision %d: %s", version, string(list.Body))
		var saved []struct {
			Body   string  `json:"body"`
			Author *string `json:"author"`
		}
		Expect(json.Unmarshal(list.Body, &saved)).To(Succeed(), "the comments are not a JSON list: %s", string(list.Body))
		var author *string
		found := false
		for _, c := range saved {
			if c.Body == body {
				author, found = c.Author, true
			}
		}
		Expect(found).To(BeTrue(), "the comment is not in the list: %s", string(list.Body))
		Expect(author).ToNot(BeNil(), "the comment was saved with no author")
		Expect(*author).To(Equal(identity), "the comment's author")
	})
})
