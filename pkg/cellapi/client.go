// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// ErrUnavailable is an outcome the client cannot know: the request did not reach the
// gateway, the answer was lost or cut short, or the gateway answered unavailable. The
// outbox may have acted. Every route makes the same request safe to send again.
var ErrUnavailable = errors.New("the cell gateway's answer is unknown")

// RefusalError is an answer of the gateway that refuses the request, with the code the
// agent acts on.
type RefusalError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *RefusalError) Error() string {
	return fmt.Sprintf("cell gateway refused the request: %d %s: %s", e.StatusCode, e.Code, e.Message)
}

// CodeOf is the code of a refusal, or "" for any other error.
func CodeOf(err error) string {
	var refusal *RefusalError
	if errors.As(err, &refusal) {
		return refusal.Code
	}
	return ""
}

// maxErrorBytes bounds the body of a refusal the client reads.
const maxErrorBytes = 64 << 10

// Client calls the cell API of one gateway.
type Client struct {
	base *url.URL
	http *http.Client
	// maxClaimBytes bounds the body of a claim's answer.
	maxClaimBytes int64
}

// ClientConfig is what a Client needs.
type ClientConfig struct {
	// BaseURL is the gateway's https URL, without a path.
	BaseURL string
	// Transport carries the requests; FileCredentials is the one an agent uses.
	Transport http.RoundTripper
	// Timeout bounds one request, its answer included.
	Timeout time.Duration
	// MaxClaimBytes bounds the answer to one claim, which carries the snapshots.
	MaxClaimBytes int64
}

// NewClient checks the configuration and returns the client.
func NewClient(cfg ClientConfig) (*Client, error) {
	base, err := url.Parse(cfg.BaseURL)
	switch {
	case err != nil:
		return nil, fmt.Errorf("cell API client: base URL: %w", err)
	case base.Scheme != "https" || base.Host == "":
		return nil, fmt.Errorf("cell API client: base URL %q is not an https URL with a host", cfg.BaseURL)
	case base.Path != "" && base.Path != "/", base.RawQuery != "", base.Fragment != "", base.User != nil:
		return nil, fmt.Errorf("cell API client: base URL %q has a path, query, fragment or user", cfg.BaseURL)
	case cfg.Transport == nil:
		return nil, errors.New("cell API client: no transport")
	case cfg.Timeout <= 0:
		return nil, fmt.Errorf("cell API client: timeout %s is not positive", cfg.Timeout)
	case cfg.MaxClaimBytes < MaxRequestBytes:
		return nil, fmt.Errorf("cell API client: max claim bytes %d is below %d", cfg.MaxClaimBytes, MaxRequestBytes)
	}
	base.Path = ""
	return &Client{
		base: base,
		http: &http.Client{
			Transport: cfg.Transport,
			Timeout:   cfg.Timeout,
			// The gateway never redirects; following one would send the reply elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		maxClaimBytes: cfg.MaxClaimBytes,
	}, nil
}

// Claim asks for up to batch due commands of the cell under a new claim.
func (c *Client) Claim(ctx context.Context, batch int32) ([]Command, error) {
	var out ClaimResponse
	if err := c.post(ctx, claimPath, ClaimRequest{Batch: batch}, &out, c.maxClaimBytes); err != nil {
		return nil, err
	}
	return out.Commands, nil
}

// Acknowledge replies to a command with what the agent read back after writing it.
func (c *Client) Acknowledge(ctx context.Context, commandID string, ack Acknowledgement) error {
	return c.reply(ctx, commandPath(commandID, "acknowledge"), ack, OutcomeAcknowledged)
}

// Defer gives a claimed command back.
func (c *Client) Defer(ctx context.Context, commandID string, d Deferral) error {
	return c.reply(ctx, commandPath(commandID, "defer"), d, OutcomeDeferred)
}

// Fail ends a claimed command with an error no retry can fix.
func (c *Client) Fail(ctx context.Context, commandID string, f Failure) error {
	return c.reply(ctx, commandPath(commandID, "fail"), f, OutcomeFailed)
}

// ReportStatus reports one observation of an environment. changed is false when the
// outbox already held it.
func (c *Client) ReportStatus(ctx context.Context, s Status) (changed bool, err error) {
	outcome, err := c.replyOneOf(ctx, statusPath, s, OutcomeAccepted, OutcomeUnchanged)
	return outcome == OutcomeAccepted, err
}

// Observe opens one report of the cell's observation session and returns its outcome.
func (c *Client) Observe(ctx context.Context, o Observation) (string, error) {
	return c.replyOneOf(ctx, observePath, o, OutcomeOpened, OutcomeTaken, OutcomeUnchanged, OutcomeStale)
}

// StatusVersions returns the status version of each environment, in the order given.
func (c *Client) StatusVersions(ctx context.Context, environmentUIDs []string) ([]int64, error) {
	if len(environmentUIDs) > MaxVersionsBatch {
		return nil, fmt.Errorf("cell API client: %d environments, above %d", len(environmentUIDs), MaxVersionsBatch)
	}
	var out StatusVersionsResponse
	if err := c.post(ctx, versionsPath, StatusVersionsRequest{EnvironmentUIDs: environmentUIDs}, &out, maxVersionsBytes); err != nil {
		return nil, err
	}
	if len(out.Versions) != len(environmentUIDs) {
		return nil, fmt.Errorf("%w: %s answered %d versions for %d environments", ErrUnavailable, versionsPath, len(out.Versions), len(environmentUIDs))
	}
	return out.Versions, nil
}

// maxVersionsBytes bounds the answer of StatusVersions: MaxVersionsBatch numbers.
const maxVersionsBytes = 64 + MaxVersionsBatch*21

func (c *Client) reply(ctx context.Context, path string, body any, want string) error {
	_, err := c.replyOneOf(ctx, path, body, want)
	return err
}

func (c *Client) replyOneOf(ctx context.Context, path string, body any, want ...string) (string, error) {
	var out OutcomeResponse
	if err := c.post(ctx, path, body, &out, maxErrorBytes); err != nil {
		return "", err
	}
	for _, w := range want {
		if out.Outcome == w {
			return w, nil
		}
	}
	return "", fmt.Errorf("%w: %s answered outcome %q, want one of %q", ErrUnavailable, path, out.Outcome, want)
}

// post sends body and decodes a 200 answer into out. Any answer the client cannot read
// in full is ErrUnavailable; a refusal with a code is a *RefusalError, except unavailable.
// An unknown outcome wraps ErrUnavailable only: its cause is kept as text, because the
// cause can be anything, even a refusal of another request that a shared context was
// cancelled with, and CodeOf must not find a code this request never got.
func (c *Client) post(ctx context.Context, path string, body, out any, maxAnswer int64) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("cell API client: encode %s: %w", path, err)
	}
	if limit := MaxRequestBytesOf(path); len(payload) > limit {
		return fmt.Errorf("cell API client: %s: the request has %d bytes, above %d", path, len(payload), limit)
	}
	target := *c.base
	target.Path = path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("cell API client: %s: %w", path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %s: %s", ErrUnavailable, path, err.Error())
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return refusal(path, resp)
	}
	if err := decodeOne(io.LimitReader(resp.Body, maxAnswer+1), maxAnswer, out); err != nil {
		return fmt.Errorf("%w: %s: %s", ErrUnavailable, path, err.Error())
	}
	return nil
}

func refusal(path string, resp *http.Response) error {
	var answer ErrorResponse
	err := decodeOne(io.LimitReader(resp.Body, maxErrorBytes+1), maxErrorBytes, &answer)
	switch {
	case err != nil || answer.Code == "":
		// Not an answer of the gateway: a proxy in the way, or a body cut short.
		return fmt.Errorf("%w: %s: status %d without a code", ErrUnavailable, path, resp.StatusCode)
	case answer.Code == CodeUnavailable:
		return fmt.Errorf("%w: %s: %s", ErrUnavailable, path, answer.Error)
	}
	return &RefusalError{StatusCode: resp.StatusCode, Code: answer.Code, Message: answer.Error}
}

// decodeOne reads exactly one JSON value of at most limit bytes from r into v.
func decodeOne(r io.Reader, limit int64, v any) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if int64(len(raw)) > limit {
		return fmt.Errorf("the answer is above %d bytes", limit)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("decode the answer: %w", err)
	}
	if dec.More() {
		return errors.New("the answer holds more than one value")
	}
	return nil
}

// RunsDue asks for up to batch runs of the cell whose generation the agent has not
// acknowledged. The answer carries the snapshots, so it is bounded like a claim's.
func (c *Client) RunsDue(ctx context.Context, batch int32) ([]RunCommand, error) {
	var out RunsDueResponse
	if err := c.post(ctx, runsDuePath, RunsDueRequest{Batch: batch}, &out, c.maxClaimBytes); err != nil {
		return nil, err
	}
	return out.Runs, nil
}

// RunsOpen asks for one page of the cell's runs that still hold their capacity.
func (c *Client) RunsOpen(ctx context.Context, afterRunID string, batch int32) ([]OpenRun, error) {
	var out RunsOpenResponse
	if err := c.post(ctx, runsOpenPath, RunsOpenRequest{AfterRunID: afterRunID, Batch: batch}, &out, c.maxClaimBytes); err != nil {
		return nil, err
	}
	return out.Runs, nil
}

// AcknowledgeRun says the agent wrote a generation of the run.
func (c *Client) AcknowledgeRun(ctx context.Context, runID string, ack RunAcknowledgement) error {
	return c.reply(ctx, runPath(runID, "acknowledge"), ack, OutcomeAcknowledged)
}

// ReportRun reports what the cell observed of a run and returns what the API did with it:
// OutcomeAccepted, OutcomeRunAhead or OutcomeRunStale.
func (c *Client) ReportRun(ctx context.Context, runID string, r RunReport) (string, error) {
	if len(r.Pods) > MaxRunPods {
		return "", fmt.Errorf("cell API client: a report of %d pods, above %d", len(r.Pods), MaxRunPods)
	}
	return c.replyOneOf(ctx, runPath(runID, "report"), r, OutcomeAccepted, OutcomeRunAhead, OutcomeRunStale)
}

// AdmitRunPod asks the start gate whether a pod of the run may run the program.
func (c *Client) AdmitRunPod(ctx context.Context, runID string, a RunAdmission) (bool, error) {
	var out RunAdmissionResponse
	if err := c.post(ctx, runPath(runID, "admit"), a, &out, maxErrorBytes); err != nil {
		return false, err
	}
	return out.Admitted, nil
}
