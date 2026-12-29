// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package webhook

import (
	"encoding/json"
	"strconv"
	"strings"
)

// deliverySubject names what a delivery is about, for the inbox to process only the
// latest delivery of each subject and never two of one subject at once: the branch of a
// repository for a push, the pull request for a pull_request event that opens, updates
// or closes its preview, the installation for one created or deleted. Each of those
// carries the whole state the platform acts on (the commit to deploy, the preview to
// build or remove, the installation to record or forget), so an older one retried after
// a newer one would undo it. An action the platform does nothing with (a label, a
// suspension) has no subject: it must not supersede one it acts on. "" when no ordering
// applies, including a payload that does not decode; the worker buries that one.
func deliverySubject(eventType string, body []byte) string {
	var event struct {
		Action     string `json:"action"`
		Ref        string `json:"ref"`
		Number     int    `json:"number"`
		Repository struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
		} `json:"repository"`
		Installation struct {
			ID int64 `json:"id"`
		} `json:"installation"`
	}
	if json.Unmarshal(body, &event) != nil {
		return ""
	}
	repo := strings.ToLower(event.Repository.FullName)
	if event.Repository.ID != 0 {
		repo = strconv.FormatInt(event.Repository.ID, 10)
	}
	switch eventType {
	case "push":
		if repo == "" || event.Ref == "" {
			return ""
		}
		return "push:" + repo + ":" + event.Ref
	case "pull_request":
		// The actions PreviewDeployer.HandlePR acts on.
		switch event.Action {
		case "opened", "synchronize", "reopened", "closed":
		default:
			return ""
		}
		if repo == "" || event.Number <= 0 {
			return ""
		}
		return "pull_request:" + repo + "#" + strconv.Itoa(event.Number)
	case "installation":
		// The actions the installation handler acts on (cmd/github_webhook_callbacks.go).
		if event.Action != "created" && event.Action != "deleted" {
			return ""
		}
		if event.Installation.ID == 0 {
			return ""
		}
		return "installation:" + strconv.FormatInt(event.Installation.ID, 10)
	}
	return ""
}
