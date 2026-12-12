// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"gopkg.in/yaml.v3"
)

// The shared rate-limit middleware counts per client (#393). Traefik keeps
// X-Forwarded-For only from the peers an environment trusts
// (traefik.forwardedHeadersTrustedIPs), and the middleware takes the rightmost
// address of that header that is none of those peers: the one the edge wrote.
// An address a client sends is to the left of it and is never the key.

type middlewareDoc struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec map[string]any `yaml:"spec"`
}

// renderMiddlewares runs the script the environment install tasks pipe into
// kubectl apply, for the environment values in envYAML.
func renderMiddlewares(t *testing.T, envYAML string) map[string]middlewareDoc {
	t.Helper()
	if _, err := exec.LookPath("yq"); err != nil {
		t.Fatalf("render-middlewares.sh needs yq (mikefarah/yq v4) on PATH: %v", err)
	}
	envFile := filepath.Join(t.TempDir(), "env.yaml")
	if err := os.WriteFile(envFile, []byte(envYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "helm", "traefik", "render-middlewares.sh"), envFile)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("render-middlewares.sh: %v: %s", err, stderr.String())
	}
	docs := map[string]middlewareDoc{}
	dec := yaml.NewDecoder(bytes.NewReader(out))
	for {
		var d middlewareDoc
		err := dec.Decode(&d)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decode the rendered middlewares: %v\n%s", err, out)
		}
		if d.Kind != "" {
			docs[d.Metadata.Name] = d
		}
	}
	return docs
}

func sourceCriterion(t *testing.T, doc middlewareDoc) any {
	t.Helper()
	rateLimit, ok := doc.Spec["rateLimit"].(map[string]any)
	if !ok {
		t.Fatalf("%s has no rateLimit: %v", doc.Metadata.Name, doc.Spec)
	}
	return rateLimit["sourceCriterion"]
}

func TestTheRateLimitKeysOnTheAddressTheTrustedPeersForwarded(t *testing.T) {
	docs := renderMiddlewares(t, "traefik:\n  forwardedHeadersTrustedIPs: [\"10.40.0.0/16\", \"100.64.0.0/16\"]\n")

	got := sourceCriterion(t, docs["rate-limit"])

	want := map[string]any{"ipStrategy": map[string]any{"excludedIPs": []any{"10.40.0.0/16", "100.64.0.0/16"}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rate-limit sourceCriterion = %v, want %v", got, want)
	}
	rateLimit := docs["rate-limit"].Spec["rateLimit"].(map[string]any)
	if rateLimit["average"] != 100 || rateLimit["burst"] != 200 || rateLimit["period"] != "1s" {
		t.Errorf("the limits themselves changed: %v", rateLimit)
	}
	for _, name := range []string{"body-limit", "marketing-site-csp"} {
		if _, ok := docs[name]; !ok {
			t.Errorf("the rendered file lost the %s middleware", name)
		}
	}
}

// Where no peer is trusted, Traefik drops X-Forwarded-For, and an ipStrategy
// over it would put every client in one empty-key bucket. Those environments
// keep keying on the remote address.
func TestTheRateLimitKeepsTheRemoteAddressWhereNoPeerIsTrusted(t *testing.T) {
	for name, env := range map[string]string{
		"no traefik values": "profile:\n  awsLoadBalancerController: false\n",
		"empty trust list":  "traefik:\n  forwardedHeadersTrustedIPs: []\n",
	} {
		t.Run(name, func(t *testing.T) {
			docs := renderMiddlewares(t, env)

			if got := sourceCriterion(t, docs["rate-limit"]); got != nil {
				t.Errorf("rate-limit sourceCriterion = %v, want none", got)
			}
		})
	}
}
