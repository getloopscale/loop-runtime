// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
)

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func rsaJWK(t *testing.T, k *rsa.PublicKey, kid string) map[string]string {
	t.Helper()
	return map[string]string{"kty": "RSA", "kid": kid, "alg": "RS256", "use": "sig",
		"n": b64(k.N.Bytes()), "e": b64(big.NewInt(int64(k.E)).Bytes())}
}

func ecJWK(t *testing.T, k *ecdsa.PublicKey, kid string) map[string]string {
	t.Helper()
	size := (k.Curve.Params().BitSize + 7) / 8
	return map[string]string{"kty": "EC", "kid": kid, "crv": "P-256", "alg": "ES256", "use": "sig",
		"x": b64(k.X.FillBytes(make([]byte, size))), "y": b64(k.Y.FillBytes(make([]byte, size)))}
}

func jwks(t *testing.T, keys ...map[string]string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"keys": keys})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func runJWKSPEMOn(stdin string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := runJWKSPEM(nil, strings.NewReader(stdin), &out, &errOut)
	return code, out.String(), errOut.String()
}

// A cluster's service account signing keys, as `kubectl get --raw /openid/v1/jwks` gives them,
// become the PEM public keys OpenBao's JWT auth validates the cluster's tokens with
// (jwt_validation_pubkeys): every key, in order, each the same key as in the JWKS.
func TestJWKSPEMPrintsEveryKeyOfTheSetAsAPEMPublicKey(t *testing.T) {
	r, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	e, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runJWKSPEMOn(jwks(t, rsaJWK(t, &r.PublicKey, "a"), ecJWK(t, &e.PublicKey, "b")))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var got []crypto.PublicKey
	rest := []byte(out)
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "PUBLIC KEY" {
			t.Fatalf("block of type %q, want PUBLIC KEY", block.Type)
		}
		k, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, k)
	}
	if strings.TrimSpace(string(rest)) != "" {
		t.Fatalf("text outside the PEM blocks: %q", rest)
	}
	if len(got) != 2 {
		t.Fatalf("%d keys, want 2:\n%s", len(got), out)
	}
	if !r.PublicKey.Equal(got[0]) || !e.PublicKey.Equal(got[1]) {
		t.Fatal("the PEM keys are not the keys of the set, in its order")
	}
}

// A set that would leave OpenBao without a key, or with a key it cannot be sure of, is refused
// with nothing on stdout: an empty set, a key of a type or curve the cluster does not sign
// with, an RSA key under 2048 bits, a point off its curve, a key that is not for signatures, input that is not a JWKS.
func TestJWKSPEMRefusesASetItCannotTurnIntoKeys(t *testing.T) {
	e, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	short, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	good := ecJWK(t, &e.PublicKey, "b")
	with := func(k, v string) map[string]string {
		c := map[string]string{}
		for kk, vv := range good {
			c[kk] = vv
		}
		c[k] = v
		return c
	}
	for name, in := range map[string]string{
		"not JSON":         "keys",
		"no keys":          `{"keys":[]}`,
		"an octet key":     jwks(t, map[string]string{"kty": "oct", "k": "c2VjcmV0"}),
		"another curve":    jwks(t, with("crv", "P-384")),
		"off the curve":    jwks(t, with("y", b64(make([]byte, 32)))),
		"for encryption":   jwks(t, with("use", "enc")),
		"bad base64":       jwks(t, with("x", "!!")),
		"a short RSA key":  jwks(t, rsaJWK(t, &short.PublicKey, "s")),
		"an RSA without e": jwks(t, map[string]string{"kty": "RSA", "n": b64([]byte{1, 2, 3})}),
	} {
		code, out, errOut := runJWKSPEMOn(in)
		if code != 1 || out != "" || errOut == "" {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want exit 1, nothing on stdout and a reason", name, code, out, errOut)
		}
	}
}
