// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// FileCredentials are the gateway's key pair and the bundle of CAs that issue cell
// certificates, read from files. Each handshake and each request reads the files and
// reloads them when what one holds changed, so the issuer rotates them by replacing the
// files (atomically, by rename). A file that does not load refuses the handshake: the
// gateway never serves with credentials it could not read.
type FileCredentials struct {
	CertFile     string
	KeyFile      string
	ClientCAFile string

	mu sync.Mutex
	// digests are the SHA-256 of the files the config was built from. A change is told by
	// content, never by size and modification time: a rotation can keep both, when it
	// lands in the same tick of the file clock.
	digests [3][sha256.Size]byte
	config  *tls.Config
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
	var files [3][]byte
	var digests [3][sha256.Size]byte
	for i, name := range []string{c.CertFile, c.KeyFile, c.ClientCAFile} {
		data, err := os.ReadFile(name)
		if err != nil {
			return nil, fmt.Errorf("cell gateway credentials: %w", err)
		}
		files[i], digests[i] = data, sha256.Sum256(data)
	}
	if c.config != nil && digests == c.digests {
		return c.config, nil
	}
	certPEM, keyPEM, bundle := files[0], files[1], files[2]
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		c.config = nil
		return nil, fmt.Errorf("cell gateway credentials: key pair %s: %w", c.CertFile, err)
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
	c.digests = digests
	return c.config, nil
}

// ClientCAs is the bundle on disk now, reloaded when its content changed; the gateway
// verifies each request's certificate against it.
func (c *FileCredentials) ClientCAs() (*x509.CertPool, error) {
	cfg, err := c.current()
	if err != nil {
		return nil, err
	}
	return cfg.ClientCAs, nil
}

var errNoCA = errors.New("no PEM certificate in the client CA bundle")
