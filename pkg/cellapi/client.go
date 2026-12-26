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
	"slices"
	"strings"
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
	// encodings is the value of a claim's SnapshotEncodingsHeader, empty for none.
	encodings string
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
	// SnapshotEncodings are the encodings of a snapshot the caller decodes besides the
	// identity, which the claims name to the gateway. None, and the gateway sends every
	// snapshot as it is.
	SnapshotEncodings []string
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
	for _, e := range cfg.SnapshotEncodings {
		if e != SnapshotEncodingGzip {
			return nil, fmt.Errorf("cell API client: snapshot encoding %q is not one the client decodes (%q)", e, SnapshotEncodingGzip)
		}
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
		encodings:     strings.Join(cfg.SnapshotEncodings, ","),
	}, nil
}

// Claim asks for up to batch due commands of the cell under a new claim.
func (c *Client) Claim(ctx context.Context, batch int32) ([]Command, error) {
	var out ClaimResponse
	var header http.Header
	if c.encodings != "" {
		header = http.Header{SnapshotEncodingsHeader: {c.encodings}}
	}
	if err := c.post(ctx, claimPath, ClaimRequest{Batch: batch, ProtocolVersion: AgentProtocol}, &out, c.maxClaimBytes, header); err != nil {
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

// Retired confirms the retirement of a claimed retire command.
func (c *Client) Retired(ctx context.Context, commandID string, r Retirement) error {
	return c.reply(ctx, commandPath(commandID, "retired"), r, OutcomeAcknowledged)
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

// StatusVersions returns the status version of each environment, in the order given, and
// the outcome of the operation of the candidate named for it (candidates[i] for
// environmentUIDs[i]).
func (c *Client) StatusVersions(ctx context.Context, environmentUIDs []string, candidates []CandidateRef) ([]int64, []CandidateOutcome, error) {
	if len(environmentUIDs) > MaxVersionsBatch {
		return nil, nil, fmt.Errorf("cell API client: %d environments, above %d", len(environmentUIDs), MaxVersionsBatch)
	}
	if len(candidates) != len(environmentUIDs) {
		return nil, nil, fmt.Errorf("cell API client: %d candidates for %d environments", len(candidates), len(environmentUIDs))
	}
	var out StatusVersionsResponse
	// A request with no environment still carries its candidates, as an empty list: the
	// gateway refuses a request without them.
	req := StatusVersionsRequest{EnvironmentUIDs: environmentUIDs, Candidates: append([]CandidateRef{}, candidates...)}
	if req.EnvironmentUIDs == nil {
		req.EnvironmentUIDs = []string{}
	}
	if err := c.post(ctx, versionsPath, req, &out, maxVersionsBytes, nil); err != nil {
		return nil, nil, err
	}
	if len(out.Versions) != len(environmentUIDs) || len(out.Outcomes) != len(environmentUIDs) {
		return nil, nil, fmt.Errorf("%w: %s answered %d versions and %d outcomes for %d environments",
			ErrUnavailable, versionsPath, len(out.Versions), len(out.Outcomes), len(environmentUIDs))
	}
	for i, o := range out.Outcomes {
		if !slices.Contains(CandidateOutcomes, o.Outcome) {
			return nil, nil, fmt.Errorf("%w: %s answered outcome %q for environment %s", ErrUnavailable, versionsPath, o.Outcome, environmentUIDs[i])
		}
	}
	return out.Versions, out.Outcomes, nil
}

// maxVersionsBytes bounds the answer of StatusVersions: MaxVersionsBatch numbers and as
// many outcomes, each with its ACTIVE revision.
const maxVersionsBytes = 64 + MaxVersionsBatch*(21+64)

func (c *Client) reply(ctx context.Context, path string, body any, want string) error {
	_, err := c.replyOneOf(ctx, path, body, want)
	return err
}

func (c *Client) replyOneOf(ctx context.Context, path string, body any, want ...string) (string, error) {
	var out OutcomeResponse
	if err := c.post(ctx, path, body, &out, maxErrorBytes, nil); err != nil {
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
func (c *Client) post(ctx context.Context, path string, body, out any, maxAnswer int64, header http.Header) error {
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
	for k, v := range header {
		req.Header[k] = v
	}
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
