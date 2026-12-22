// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellapi

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"
)

// ErrNoServerCA is returned for a server CA bundle file that holds no PEM certificate.
var ErrNoServerCA = errors.New("no PEM certificate in the server CA bundle")

// FileCredentials are the cell's key pair and the bundle of CAs that issue the gateway's
// certificate, read from files. Each request checks the files and, when one changed,
// builds a new transport with them, so the issuer rotates them by replacing the files
// (atomically, by rename). A file that does not load fails the request: the agent never
// connects with credentials it could not read. A connection already open keeps the
// credentials it was opened with until it closes; the gateway closes every connection at
// its maximum age.
type FileCredentials struct {
	CertFile     string
	KeyFile      string
	ServerCAFile string

	mu        sync.Mutex
	stamps    [3]fileStamp
	transport *http.Transport
}

type fileStamp struct {
	modTime time.Time
	size    int64
}

// Load reads the files now, so an agent with unreadable credentials fails at start.
func (c *FileCredentials) Load() error {
	_, err := c.current()
	return err
}

// RoundTrip sends the request over mutual TLS with the credentials on disk now.
func (c *FileCredentials) RoundTrip(req *http.Request) (*http.Response, error) {
	t, err := c.current()
	if err != nil {
		return nil, err
	}
	return t.RoundTrip(req)
}

func (c *FileCredentials) current() (*http.Transport, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var stamps [3]fileStamp
	for i, name := range []string{c.CertFile, c.KeyFile, c.ServerCAFile} {
		info, err := os.Stat(name)
		if err != nil {
			c.drop()
			return nil, fmt.Errorf("cell credentials: %w", err)
		}
		stamps[i] = fileStamp{modTime: info.ModTime(), size: info.Size()}
	}
	if c.transport != nil && stamps == c.stamps {
		return c.transport, nil
	}
	c.drop()
	pair, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("cell credentials: key pair %s: %w", c.CertFile, err)
	}
	bundle, err := os.ReadFile(c.ServerCAFile)
	if err != nil {
		return nil, fmt.Errorf("cell credentials: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(bundle) {
		return nil, fmt.Errorf("cell credentials: %s: %w", c.ServerCAFile, ErrNoServerCA)
	}
	c.transport = &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{pair},
			RootCAs:      pool,
		},
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   2,
	}
	c.stamps = stamps
	return c.transport, nil
}

// drop forgets the transport, closing its idle connections; requests in flight on it
// finish.
func (c *FileCredentials) drop() {
	if c.transport != nil {
		c.transport.CloseIdleConnections()
		c.transport = nil
	}
}
