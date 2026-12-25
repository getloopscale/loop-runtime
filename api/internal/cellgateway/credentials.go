// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// FileCredentials are the gateway's key pair and the bundle of CAs that issue cell
// certificates, read from files. Each handshake checks the files and reloads them when one
// changed, so the issuer rotates them by replacing the files (atomically, by rename). A
// file that does not load refuses the handshake: the gateway never serves with
// credentials it could not read.
type FileCredentials struct {
	CertFile     string
	KeyFile      string
	ClientCAFile string

	mu     sync.Mutex
	stamps [3]fileStamp
	config *tls.Config
}

type fileStamp struct {
	modTime time.Time
	size    int64
}

// TLSConfig is the server configuration: TLS 1.3, and a client certificate that chains to
// the bundle, required on every connection.
func (c *FileCredentials) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return c.current()
		},
	}
}

// Load reads the files now; the gateway calls it before it listens, so a deployment with
// unreadable credentials fails at start.
func (c *FileCredentials) Load() error {
	_, err := c.current()
	return err
}

func (c *FileCredentials) current() (*tls.Config, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var stamps [3]fileStamp
	for i, name := range []string{c.CertFile, c.KeyFile, c.ClientCAFile} {
		info, err := os.Stat(name)
		if err != nil {
			return nil, fmt.Errorf("cell gateway credentials: %w", err)
		}
		stamps[i] = fileStamp{modTime: info.ModTime(), size: info.Size()}
	}
	if c.config != nil && stamps == c.stamps {
		return c.config, nil
	}
	pair, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil {
		c.config = nil
		return nil, fmt.Errorf("cell gateway credentials: key pair %s: %w", c.CertFile, err)
	}
	bundle, err := os.ReadFile(c.ClientCAFile)
	if err != nil {
		c.config = nil
		return nil, fmt.Errorf("cell gateway credentials: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(bundle) {
		c.config = nil
		return nil, fmt.Errorf("cell gateway credentials: %s: %w", c.ClientCAFile, errNoCA)
	}
	c.config = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{pair},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		// The handshake has verified the chain the client sent, intermediates included;
		// this holds it to the cell profile. Each request checks it again.
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verifyCellCertificate(cs.PeerCertificates, pool, time.Now())
		},
		// A resumed session would carry a certificate verified against an older bundle,
		// or one that expired since: every connection verifies its certificate anew.
		SessionTicketsDisabled: true,
	}
	c.stamps = stamps
	return c.config, nil
}

// ClientCAs is the bundle on disk now, reloaded when its file changed; the gateway
// verifies each request's certificate against it.
func (c *FileCredentials) ClientCAs() (*x509.CertPool, error) {
	cfg, err := c.current()
	if err != nil {
		return nil, err
	}
	return cfg.ClientCAs, nil
}

var errNoCA = errors.New("no PEM certificate in the client CA bundle")
