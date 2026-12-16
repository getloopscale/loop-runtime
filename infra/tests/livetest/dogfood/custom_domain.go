// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// What the custom domain step of the app lifecycle journey needs from the environment.
//
// The domain is a name in a zone outside the platform, the way a customer's is. Its CNAME
// points at the edge, and the name of its verification record is a CNAME to a record in the
// platform's zone, which the journey can write: the value changes with every run, and the
// customer's zone stays as it is.
const (
	// CustomDomainEnv names the domain the journey attaches. Unset, the step fails.
	CustomDomainEnv = "LOOP_RUNTIME_DOGFOOD_CUSTOM_DOMAIN"
	// VerifyZoneEnv names the zone that holds the record the verification name points to.
	VerifyZoneEnv = "LOOP_RUNTIME_DOGFOOD_VERIFY_ZONE"
	// VerifyRecordEnv names that record, relative to the zone.
	VerifyRecordEnv = "LOOP_RUNTIME_DOGFOOD_VERIFY_RECORD"
	// DNSTokenFileEnv names the file with the token of the zone's DNS API.
	DNSTokenFileEnv = "LOOP_RUNTIME_DOGFOOD_DNS_TOKEN_FILE" // #nosec G101 -- the name of a variable, not a credential

	// CloudflareAPI is the DNS API of the provider that hosts the platform's zone. The zone
	// moved from Hostinger to Cloudflare's nameservers on 2026-12-02, and a record written
	// at Hostinger since is answered by no resolver.
	CloudflareAPI = "https://api.cloudflare.com/client/v4"
	// verificationRecordTTL is the TTL of the record the journey writes. A resolver keeps
	// the value of the run before for that long.
	verificationRecordTTL = 60
)

// CustomDomainSetup is the custom domain the journey attaches and where its verification
// record is written.
type CustomDomainSetup struct {
	Domain    string
	Zone      string
	Record    string
	TokenFile string
}

// CustomDomainFromEnv reads the setup. ok is false when no domain is named.
func CustomDomainFromEnv() (setup CustomDomainSetup, ok bool) {
	setup = CustomDomainSetup{
		Domain:    os.Getenv(CustomDomainEnv),
		Zone:      os.Getenv(VerifyZoneEnv),
		Record:    os.Getenv(VerifyRecordEnv),
		TokenFile: os.Getenv(DNSTokenFileEnv),
	}
	return setup, setup.Domain != ""
}

// DNSZone writes records of one zone through the Cloudflare API. The token needs Zone Read
// and DNS Edit on that zone.
type DNSZone struct {
	BaseURL   string
	Client    *http.Client
	Zone      string
	TokenFile string
}

// SetTXTRecord makes value the only TXT record at name, which is relative to the zone.
// An error names the request and the answer, never the token.
func (z DNSZone) SetTXTRecord(ctx context.Context, name, value string) error {
	token, err := os.ReadFile(z.TokenFile)
	if err != nil {
		return fmt.Errorf("read the DNS token: %w", err)
	}
	api := cloudflareClient{base: strings.TrimRight(z.BaseURL, "/"), client: z.Client, token: strings.TrimSpace(string(token))}

	var zones []struct {
		ID string `json:"id"`
	}
	if err := api.call(ctx, http.MethodGet, "/zones?name="+url.QueryEscape(z.Zone), nil, &zones); err != nil {
		return err
	}
	if len(zones) != 1 {
		return fmt.Errorf("the DNS token sees %d zones named %s, want 1", len(zones), z.Zone)
	}
	records := "/zones/" + url.PathEscape(zones[0].ID) + "/dns_records"

	fqdn := name + "." + z.Zone
	var existing []struct {
		ID string `json:"id"`
	}
	if err := api.call(ctx, http.MethodGet, records+"?type=TXT&name="+url.QueryEscape(fqdn), nil, &existing); err != nil {
		return err
	}
	record := map[string]any{"type": "TXT", "name": fqdn, "content": value, "ttl": verificationRecordTTL}
	if len(existing) == 0 {
		return api.call(ctx, http.MethodPost, records, record, nil)
	}
	if err := api.call(ctx, http.MethodPut, records+"/"+url.PathEscape(existing[0].ID), record, nil); err != nil {
		return err
	}
	for _, extra := range existing[1:] {
		if err := api.call(ctx, http.MethodDelete, records+"/"+url.PathEscape(extra.ID), nil, nil); err != nil {
			return err
		}
	}
	return nil
}

// cloudflareClient makes one Cloudflare API call and decodes its result.
type cloudflareClient struct {
	base   string
	client *http.Client
	token  string
}

func (c cloudflareClient) call(ctx context.Context, method, path string, body, result any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode the body of %s %s: %w", method, path, err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return fmt.Errorf("build %s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%s %s answered HTTP %d: %s", method, path, resp.StatusCode, truncate(string(answer), 300))
	}
	if result == nil {
		return nil
	}
	var envelope struct {
		Success bool            `json:"success"`
		Result  json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(answer, &envelope); err != nil {
		return fmt.Errorf("decode the answer of %s %s: %w", method, path, err)
	}
	if !envelope.Success {
		return fmt.Errorf("%s %s did not succeed: %s", method, path, truncate(string(answer), 300))
	}
	if err := json.Unmarshal(envelope.Result, result); err != nil {
		return fmt.Errorf("decode the result of %s %s: %w", method, path, err)
	}
	return nil
}

// TXTAnswers reports whether a lookup of name answers value. A name with no record is
// (false, nil); a CNAME on the way is followed by the resolver.
func TXTAnswers(ctx context.Context, name, value string) (bool, error) {
	records, err := net.DefaultResolver.LookupTXT(ctx, name)
	if err != nil {
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			return false, nil
		}
		return false, err
	}
	for _, record := range records {
		if record == value {
			return true, nil
		}
	}
	return false, nil
}

// DomainVerification is the TXT record that proves control of a domain.
type DomainVerification struct {
	TXTName  string `json:"txt_name"`
	TXTValue string `json:"txt_value"`
}

// DomainTLS is what the API recorded about a domain's certificate.
type DomainTLS struct {
	Status    string     `json:"status"`
	ExpiresAt *time.Time `json:"expires_at"`
}

// DomainRecord is a custom domain as the API answers it.
type DomainRecord struct {
	Domain            string              `json:"domain"`
	Status            string              `json:"status"`
	CNAMETarget       string              `json:"cname_target"`
	Verification      *DomainVerification `json:"verification"`
	VerificationError string              `json:"verification_error"`
	TLS               *DomainTLS          `json:"tls"`
}

// AddDomain attaches domain to an app of a project's environment.
func (e *Engine) AddDomain(ctx context.Context, domain, project, app, environment string) (DomainRecord, error) {
	var out DomainRecord
	body := map[string]string{"domain": domain, "project": project, "app": app, "environment": environment}
	err := e.json(ctx, http.MethodPost, "/api/v1/domains", idempotencyKey(), body, &out)
	return out, err
}

// VerifyDomain asks the API to look the verification record up now. The API allows one
// call every 30 seconds for a domain.
func (e *Engine) VerifyDomain(ctx context.Context, domain string) (DomainRecord, error) {
	var out DomainRecord
	err := e.json(ctx, http.MethodPost, "/api/v1/domains/"+url.PathEscape(domain)+"/verify", idempotencyKey(), nil, &out)
	return out, err
}

// GetDomain reads one domain. IsNotFound tells a domain that does not exist.
func (e *Engine) GetDomain(ctx context.Context, domain string) (DomainRecord, error) {
	var out DomainRecord
	err := e.json(ctx, http.MethodGet, "/api/v1/domains/"+url.PathEscape(domain), nil, nil, &out)
	return out, err
}

// ListDomains reads the tenant's domains, as the dashboard does.
func (e *Engine) ListDomains(ctx context.Context) ([]DomainRecord, error) {
	var out struct {
		Domains []DomainRecord `json:"domains"`
	}
	err := e.json(ctx, http.MethodGet, "/api/v1/domains", nil, nil, &out)
	return out.Domains, err
}

// DeleteDomain starts the removal of a domain.
func (e *Engine) DeleteDomain(ctx context.Context, domain string) error {
	return e.json(ctx, http.MethodDelete, "/api/v1/domains/"+url.PathEscape(domain), idempotencyKey(), nil, nil)
}

// IsNotFound reports whether err is the API's answer for something that does not exist.
func IsNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "answered HTTP 404")
}

// EdgeFleetContextEnv names the kubectl context of the cluster that runs loop-edge, the
// fleet that serves custom domains in production. Where the public edge is something else
// (the host's Caddy on staging), the journey also asks the fleet for the domain.
const EdgeFleetContextEnv = "LOOP_RUNTIME_DOGFOOD_EDGE_FLEET_CONTEXT"

const (
	edgeFleetNamespace = "loop-runtime-system"
	edgeFleetService   = "service/loop-edge"
)

var forwardingLine = regexp.MustCompile(`^Forwarding from 127\.0\.0\.1:(\d+) -> \d+`)

// forwardedPort reads the local port from a line `kubectl port-forward` prints.
func forwardedPort(line string) (string, bool) {
	m := forwardingLine.FindStringSubmatch(line)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// forwardService forwards a free local port to port of service, in the cluster behind
// kubeContext, until ctx ends, and returns the local address.
func forwardService(ctx context.Context, kubeContext, namespace, service string, port int) (string, error) {
	forwardCtx, stop := context.WithCancel(ctx)
	forward := exec.CommandContext(forwardCtx, "kubectl", "--context", kubeContext, "-n", namespace,
		"port-forward", service, fmt.Sprintf(":%d", port))
	stdout, err := forward.StdoutPipe()
	if err != nil {
		stop()
		return "", fmt.Errorf("port-forward to %s: %w", service, err)
	}
	var stderr bytes.Buffer
	forward.Stderr = &stderr
	if err := forward.Start(); err != nil {
		stop()
		return "", fmt.Errorf("port-forward to %s: %w", service, err)
	}
	lines := bufio.NewScanner(stdout)
	for lines.Scan() {
		if local, ok := forwardedPort(lines.Text()); ok {
			go func() {
				defer stop()
				_, _ = io.Copy(io.Discard, stdout)
				_ = forward.Wait()
			}()
			return net.JoinHostPort("127.0.0.1", local), nil
		}
	}
	stop()
	_ = forward.Wait()
	return "", fmt.Errorf("port-forward to %s on %s printed no local port: %s", service, kubeContext, truncate(stderr.String(), 300))
}

// RequestThroughFleet requests https://<domain><path> from the loop-edge Service of the
// cluster behind kubeContext, through a port-forward, and returns the status.
//
// The certificate is not checked. A fleet with no public address issues from its own
// authority, and this request asks whether the fleet knows the host and reaches its cell;
// the certificate a visitor sees is checked on the public address.
func RequestThroughFleet(ctx context.Context, kubeContext, domain, path string) (int, error) {
	forwardCtx, stop := context.WithCancel(ctx)
	defer stop()
	address, err := forwardService(forwardCtx, kubeContext, edgeFleetNamespace, edgeFleetService, 443)
	if err != nil {
		return 0, err
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, address)
			},
			TLSClientConfig: &tls.Config{ServerName: domain, InsecureSkipVerify: true}, // #nosec G402 -- see the function's comment
		},
	}
	defer client.CloseIdleConnections()
	return CallApp(ctx, client, "https://"+domain, path)
}
