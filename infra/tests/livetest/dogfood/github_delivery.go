// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

// GitHubAppFileEnv names the file of the environment's GitHub App, a JSON object whose
// "webhook-secret" GitHub signs its deliveries with (infra/validate/validate.sh).
const GitHubAppFileEnv = "LOOP_RUNTIME_DOGFOOD_GITHUB_APP_FILE"

// LoadGitHubWebhookSecret reads the secret the environment's GitHub App signs its webhook
// deliveries with. The value is only ever used to sign; no error names it.
func LoadGitHubWebhookSecret() (string, error) {
	path := os.Getenv(GitHubAppFileEnv)
	if path == "" {
		return "", fmt.Errorf("%s is not set: the journey signs its deliveries as the environment's GitHub App does", GitHubAppFileEnv)
	}
	raw, err := os.ReadFile(path) //nolint:gosec // the file validate.sh names
	if err != nil {
		return "", fmt.Errorf("the GitHub App file: %w", err)
	}
	var app struct {
		WebhookSecret string `json:"webhook-secret"`
	}
	if err := json.Unmarshal(raw, &app); err != nil {
		return "", errors.New("the GitHub App file is not a JSON object")
	}
	if app.WebhookSecret == "" {
		return "", errors.New(`the GitHub App file has no "webhook-secret"`)
	}
	return app.WebhookSecret, nil
}

// SignGitHubDelivery is the X-Hub-Signature-256 GitHub sends with body: sha256= and the
// hex HMAC-SHA256 of the body with the webhook's secret.
func SignGitHubDelivery(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// GitHubPush is the part of a GitHub push event the platform reads.
type GitHubPush struct {
	Repo, Branch, Before, After string
	InstallationID              int64
}

// Body is the push event GitHub would send for p.
func (p GitHubPush) Body() ([]byte, error) {
	name := p.Repo
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	return json.Marshal(map[string]any{
		"ref":    "refs/heads/" + p.Branch,
		"before": p.Before,
		"after":  p.After,
		"repository": map[string]any{
			"name": name, "full_name": p.Repo, "default_branch": p.Branch,
		},
		"sender":       map[string]any{"login": "loopscale-validate"},
		"head_commit":  map[string]any{"id": p.After, "message": "Validation run"},
		"installation": map[string]any{"id": p.InstallationID},
	})
}

// GitHubDeliveryAnswer is how the platform answered a delivery.
type GitHubDeliveryAnswer struct {
	Status int
	Body   string
}

// DeliverGitHubEvent posts body to the environment's GitHub webhook at appBaseURL the way
// GitHub does: the event and the delivery id in their headers, the body signed with secret.
func DeliverGitHubEvent(ctx context.Context, client *http.Client, appBaseURL, event, deliveryID string, body []byte, secret string) (GitHubDeliveryAnswer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(appBaseURL, "/")+"/api/v1/webhooks/github", bytes.NewReader(body))
	if err != nil {
		return GitHubDeliveryAnswer{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "GitHub-Hookshot/validate")
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", deliveryID)
	req.Header.Set("X-Hub-Signature-256", SignGitHubDelivery(secret, body))
	resp, err := client.Do(req)
	if err != nil {
		return GitHubDeliveryAnswer{}, fmt.Errorf("deliver %s %s: %w", event, deliveryID, err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return GitHubDeliveryAnswer{Status: resp.StatusCode, Body: strings.TrimSpace(string(answer))}, nil
}

// APILogLines reads the logs loop-runtime-api wrote in the last since, on the cluster
// CoreContextEnv names, and keeps the lines that hold every one of contains.
func APILogLines(ctx context.Context, since time.Duration, contains ...string) ([]string, error) {
	core := os.Getenv(CoreContextEnv)
	if core == "" {
		return nil, fmt.Errorf("set %s to the kubectl context of the cluster that runs loop-runtime-api", CoreContextEnv)
	}
	cmd := exec.CommandContext(ctx, "kubectl", "--context", core, "-n", "loop-runtime-system", //nolint:gosec // the journey's own context
		"logs", "-l", "app.kubernetes.io/name=loop-runtime-api", "-c", "api", "--tail=-1", "--prefix",
		"--since="+since.Round(time.Second).String())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("read the logs of loop-runtime-api: %w: %s", err, truncate(strings.TrimSpace(stderr.String()), 300))
	}
	return LinesHolding(string(out), contains...), nil
}

// LinesHolding keeps the lines of text that hold every one of contains.
func LinesHolding(text string, contains ...string) []string {
	var kept []string
	for _, line := range strings.Split(text, "\n") {
		holds := line != ""
		for _, c := range contains {
			holds = holds && strings.Contains(line, c)
		}
		if holds {
			kept = append(kept, line)
		}
	}
	return kept
}
