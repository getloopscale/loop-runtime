// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// jwks-pem subcommand: a cluster's service account signing keys as PEM public keys.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
)

const jwksPEMHelpText = `loop-runtime-ops jwks-pem: a JWKS as PEM public keys

USAGE:
  kubectl --context <cluster> get --raw /openid/v1/jwks | loop-runtime-ops jwks-pem

Reads a JSON Web Key Set on stdin, the service account signing keys a cluster publishes, and
prints each key as a PEM public key, in the order of the set: the form OpenBao's JWT auth takes
in jwt_validation_pubkeys. Only signing keys are accepted: RSA of 2048 bits or more, and EC on
P-256, P-384 or P-521. Any other key, or a set with no key, exits 1 and prints nothing.
`

// minRSABits is the smallest RSA key accepted: a shorter one does not protect the tokens it signs.
const minRSABits = 2048

type jsonWebKey struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Crv string `json:"crv"`
	N   string `json:"n"`
	E   string `json:"e"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func runJWKSPEMMain(args []string) int {
	return runJWKSPEM(args, os.Stdin, os.Stdout, os.Stderr)
}

func runJWKSPEM(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	switch {
	case len(args) == 0:
	case len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help"):
		_, _ = io.WriteString(stdout, jwksPEMHelpText)
		return 0
	default:
		_, _ = io.WriteString(stderr, "loop-runtime-ops jwks-pem: unexpected arguments\n\n"+jwksPEMHelpText)
		return 1
	}
	var set struct {
		Keys []jsonWebKey `json:"keys"`
	}
	if err := json.NewDecoder(stdin).Decode(&set); err != nil {
		fmt.Fprintf(stderr, "loop-runtime-ops jwks-pem: stdin is not a JWKS: %v\n", err)
		return 1
	}
	if len(set.Keys) == 0 {
		fmt.Fprint(stderr, "loop-runtime-ops jwks-pem: the set has no key\n")
		return 1
	}
	// Every key is checked before anything is printed, so a refused set leaves stdout empty.
	var out []byte
	for i, k := range set.Keys {
		der, err := publicKeyDER(k)
		if err != nil {
			fmt.Fprintf(stderr, "loop-runtime-ops jwks-pem: key %d: %v\n", i, err)
			return 1
		}
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})...)
	}
	if _, err := stdout.Write(out); err != nil {
		fmt.Fprintf(stderr, "loop-runtime-ops jwks-pem: write stdout: %v\n", err)
		return 5
	}
	return 0
}

func publicKeyDER(k jsonWebKey) ([]byte, error) {
	if k.Use != "" && k.Use != "sig" {
		return nil, fmt.Errorf("use %q is not sig", k.Use)
	}
	var pub any
	switch k.Kty {
	case "RSA":
		n, err := jwkInt(k.N, "n")
		if err != nil {
			return nil, err
		}
		e, err := jwkInt(k.E, "e")
		if err != nil {
			return nil, err
		}
		if n.BitLen() < minRSABits {
			return nil, fmt.Errorf("RSA key of %d bits, under %d", n.BitLen(), minRSABits)
		}
		if !e.IsInt64() || e.Int64() < 3 || e.Int64()%2 == 0 || e.Int64() > 1<<31-1 {
			return nil, errors.New("RSA exponent out of range")
		}
		pub = &rsa.PublicKey{N: n, E: int(e.Int64())}
	case "EC":
		curve, ok := map[string]elliptic.Curve{"P-256": elliptic.P256(), "P-384": elliptic.P384(), "P-521": elliptic.P521()}[k.Crv]
		if !ok {
			return nil, fmt.Errorf("curve %q is not P-256, P-384 or P-521", k.Crv)
		}
		x, err := jwkInt(k.X, "x")
		if err != nil {
			return nil, err
		}
		y, err := jwkInt(k.Y, "y")
		if err != nil {
			return nil, err
		}
		size := (curve.Params().BitSize + 7) / 8
		if x.BitLen() > size*8 || y.BitLen() > size*8 {
			return nil, errors.New("EC coordinate longer than the curve")
		}
		point := append([]byte{4}, append(x.FillBytes(make([]byte, size)), y.FillBytes(make([]byte, size))...)...)
		key, err := ecdsa.ParseUncompressedPublicKey(curve, point)
		if err != nil {
			return nil, fmt.Errorf("EC point: %w", err)
		}
		pub = key
	default:
		return nil, fmt.Errorf("key type %q is not RSA or EC", k.Kty)
	}
	return x509.MarshalPKIXPublicKey(pub)
}

func jwkInt(field, name string) (*big.Int, error) {
	if field == "" {
		return nil, fmt.Errorf("no %s", name)
	}
	raw, err := base64.RawURLEncoding.DecodeString(field)
	if err != nil {
		return nil, fmt.Errorf("%s is not base64url: %w", name, err)
	}
	return new(big.Int).SetBytes(raw), nil
}
