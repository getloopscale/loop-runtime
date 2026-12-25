// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

package dogfood

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// SandboxInternalAddrsEnv names what a sandbox must never reach: space-separated
// host:port pairs inside the platform. The defaults are the cloud metadata address,
// the sandbox API and SSH on the gateway of the core VPC, the emulator on its own
// network, the host on Docker's bridge and the bridge of the kind clusters.
const SandboxInternalAddrsEnv = "LOOP_RUNTIME_DOGFOOD_SANDBOX_INTERNAL_ADDRS"

// A customer's code sandboxes, through loop-console's /v1/sandboxes with the token of
// the validation identity: the credential a customer already holds, and nothing of the
// sandbox service's own.
var _ = Describe("Sandbox — code sandboxes with the LoopScale credential", Label("live", "dogfood", "sandbox"), Ordered, func() {
	var (
		env    Env
		jwt    string
		client *http.Client
		base   string
		images sandboxImages
	)

	// call sends one request and decodes a JSON object answer, when there is one.
	call := func(method, path string, body any) (int, map[string]any) {
		GinkgoHelper()
		var payload io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			Expect(err).ToNot(HaveOccurred())
			payload = bytes.NewReader(raw)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, method, base+path, payload)
		Expect(err).ToNot(HaveOccurred())
		req.Header.Set("Authorization", "Bearer "+jwt)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		Expect(err).ToNot(HaveOccurred(), "%s %s", method, path)
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		Expect(err).ToNot(HaveOccurred())
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		if out == nil {
			out = map[string]any{"raw": string(raw)}
		}
		return resp.StatusCode, out
	}

	create := func(network map[string]any) string {
		GinkgoHelper()
		body := images.createBody(map[string]any{"ttl_seconds": 900, "metadata": map[string]string{"journey": "sandbox"}})
		if network != nil {
			body["network"] = network
		}
		status, sb := call(http.MethodPost, "/v1/sandboxes", body)
		Expect(status).To(Equal(http.StatusCreated), "create sandbox: %v", sb)
		Expect(sb["state"]).To(Equal("running"))
		id, _ := sb["id"].(string)
		Expect(id).ToNot(BeEmpty())
		DeferCleanup(func() { call(http.MethodDelete, "/v1/sandboxes/"+id, nil) })
		return id
	}

	// run executes a command and returns its exit code and combined output.
	run := func(id string, cmd ...string) (int, string) {
		GinkgoHelper()
		status, res := call(http.MethodPost, "/v1/sandboxes/"+id+"/executions", map[string]any{"cmd": cmd, "timeout_ms": 300000})
		Expect(status).To(Equal(http.StatusOK), "exec %v: %v", cmd, res)
		code, ok := res["exit_code"].(float64)
		Expect(ok).To(BeTrue(), "no exit_code in %v", res)
		return int(code), fmt.Sprint(res["stdout"], res["stderr"])
	}

	fetch := func(id, url string) int {
		GinkgoHelper()
		code, _ := run(id, "python3", "-c", fmt.Sprintf("import urllib.request; urllib.request.urlopen(%q, timeout=15)", url))
		return code
	}

	denials := func(id string) []map[string]any {
		GinkgoHelper()
		status, out := call(http.MethodGet, "/v1/sandboxes/"+id+"/network/denials", nil)
		Expect(status).To(Equal(http.StatusOK), "list denials: %v", out)
		list, _ := out["denials"].([]any)
		rows := make([]map[string]any, 0, len(list))
		for _, d := range list {
			if row, ok := d.(map[string]any); ok {
				rows = append(rows, row)
			}
		}
		return rows
	}

	BeforeAll(func() {
		env = DefaultEnv()
		base = env.AppBaseURL
		client = &http.Client{Timeout: 6 * time.Minute}
		var err error
		jwt, err = LoadJWT(env)
		Expect(err).ToNot(HaveOccurred(), "JWT seed required")

		// Whether a create names an image follows what the deployment runs: the container
		// driver runs python:3.12-slim, and the firecracker driver boots its own root
		// filesystem and refuses an image (getloopscale/loop-sandbox#107).
		status, caps := call(http.MethodGet, "/v1/capabilities", nil)
		Expect(status).To(Equal(http.StatusOK), "capabilities: %v", caps)
		images, err = sandboxImagesFrom(caps)
		Expect(err).ToNot(HaveOccurred())
	})

	It("refuses a caller with no credential", func() {
		req, err := http.NewRequest(http.MethodGet, base+"/v1/sandboxes", nil)
		Expect(err).ToNot(HaveOccurred())
		resp, err := client.Do(req)
		Expect(err).ToNot(HaveOccurred())
		defer resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
	})

	// The driver is the one the environment deploys (LOOP_RUNTIME_DOGFOOD_SANDBOX_DRIVER):
	// container on staging, firecracker on preprod (#889).
	It("runs the environment's driver, which gives sandboxes a network", func() {
		driver := os.Getenv(SandboxDriverEnv)
		want, err := sandboxCapabilitiesFor(driver)
		Expect(err).ToNot(HaveOccurred())
		status, caps := call(http.MethodGet, "/v1/capabilities", nil)
		Expect(status).To(Equal(http.StatusOK), "capabilities: %v", caps)
		Expect(caps["driver"]).To(Equal(driver), "the sandbox service runs another driver than the environment deploys")
		supported := map[string]bool{}
		list, _ := caps["capabilities"].([]any)
		for _, c := range list {
			if row, ok := c.(map[string]any); ok {
				supported[fmt.Sprint(row["name"])], _ = row["supported"].(bool)
			}
		}
		for _, name := range want {
			Expect(supported[name]).To(BeTrue(), "capability %s under the %s driver", name, driver)
		}
		Expect(images.fit(driver)).To(Succeed())
	})

	Context("a sandbox with no rules", Ordered, func() {
		var id string

		BeforeAll(func() { id = create(nil) })

		It("is listed for its tenant", func() {
			status, out := call(http.MethodGet, "/v1/sandboxes", nil)
			Expect(status).To(Equal(http.StatusOK))
			var ids []string
			list, _ := out["sandboxes"].([]any)
			for _, s := range list {
				if row, ok := s.(map[string]any); ok {
					ids = append(ids, fmt.Sprint(row["id"]))
				}
			}
			Expect(ids).To(ContainElement(id))
		})

		It("answers a program that does not exist with exit code 127", func() {
			code, out := run(id, "journey-program-that-is-not-there")
			Expect(code).To(Equal(127), "a missing program is a result, not an error: %s", out)
		})

		It("runs Python, and installs pandas with a plain pip install where the deployment runs images", func() {
			if !images.Supported {
				// The firecracker root filesystem has python3 with its standard library, and no
				// pip and little free space: installing pandas there needs a template built from
				// an image (getloopscale/loop-sandbox#109). Until then the journey proves the
				// interpreter the root filesystem has.
				code, out := run(id, "python3", "-c", `import json; print(sum(json.loads("[1, 2]")))`)
				Expect(code).To(Equal(0), "python3: %s", out)
				Expect(strings.TrimSpace(out)).To(Equal("3"))
				return
			}
			code, out := run(id, "pip", "install", "pandas")
			Expect(code).To(Equal(0), "pip install pandas: %s", out)

			code, out = run(id, "python3", "-c", `import pandas; print(pandas.DataFrame({"a": [1, 2]}).a.sum())`)
			Expect(code).To(Equal(0), "import pandas: %s", out)
			Expect(strings.TrimSpace(out)).To(Equal("3"))
		})

		It("never reaches an address inside the platform", func() {
			addrs := strings.Fields(os.Getenv(SandboxInternalAddrsEnv))
			Expect(addrs).ToNot(BeEmpty(), "%s names no address: they differ in each environment", SandboxInternalAddrsEnv)
			// The guard accepts the connection itself and closes it, so a connect that
			// succeeds proves nothing. What counts is that no byte of the destination
			// comes back: the probe exits 3 when one does.
			const probe = `import socket, sys
try:
    s = socket.create_connection((%q, %s), timeout=6)
    s.sendall(b"GET / HTTP/1.0\r\n\r\n")
    data = s.recv(1)
except OSError:
    sys.exit(0)
sys.exit(3 if data else 0)`
			for _, addr := range addrs {
				host, port, _ := strings.Cut(addr, ":")
				code, out := run(id, "python3", "-c", fmt.Sprintf(probe, host, port))
				Expect(code).To(Equal(0), "the sandbox got an answer from %s: %s", addr, out)
			}
			refused := map[string]bool{}
			for _, d := range denials(id) {
				refused[fmt.Sprint(d["destination"])] = true
			}
			for _, addr := range addrs {
				Expect(refused[addr]).To(BeTrue(), "no denial recorded for %s", addr)
			}
		})

		It("is gone after it is destroyed", func() {
			status, _ := call(http.MethodDelete, "/v1/sandboxes/"+id, nil)
			Expect(status).To(Equal(http.StatusNoContent))
			status, _ = call(http.MethodGet, "/v1/sandboxes/"+id, nil)
			Expect(status).To(Equal(http.StatusNotFound))
		})
	})

	Context("a sandbox restricted to pypi.org", Ordered, func() {
		var id string

		BeforeAll(func() {
			id = create(map[string]any{"allow_out": []string{"pypi.org"}, "deny_out": []string{"0.0.0.0/0"}})
		})

		It("reaches pypi.org and is refused example.com", func() {
			Expect(fetch(id, "https://pypi.org/simple/pip/")).To(Equal(0), "pypi.org is in allow_out")
			Expect(fetch(id, "https://example.com/")).ToNot(Equal(0), "example.com is outside allow_out")
		})

		It("records the refused connection", func() {
			var hosts []string
			for _, d := range denials(id) {
				hosts = append(hosts, fmt.Sprint(d["host"]))
			}
			Expect(hosts).To(ContainElement("example.com"))
		})

		It("follows new rules while it runs", func() {
			status, applied := call(http.MethodPut, "/v1/sandboxes/"+id+"/network",
				map[string]any{"allow_out": []string{"pypi.org", "example.com"}, "deny_out": []string{"0.0.0.0/0"}})
			Expect(status).To(Equal(http.StatusOK), "update network: %v", applied)

			Expect(fetch(id, "https://example.com/")).To(Equal(0), "example.com was added to allow_out")
			Expect(fetch(id, "https://example.org/")).ToNot(Equal(0), "example.org is still outside allow_out")
		})
	})

	// What the Secrets screen of the console promises: a secret reaches a sandbox created with
	// its name as an environment variable, a replaced value is read by the next command of a
	// sandbox that is already running, and deleting the secret stops that sandbox's commands.
	Context("a sandbox created with a secret", Ordered, func() {
		const name = "JOURNEY_SANDBOX_SECRET"
		var id string

		put := func(value string) {
			GinkgoHelper()
			status, out := call(http.MethodPut, "/v1/secrets/"+name, map[string]any{"value": value})
			Expect(status).To(BeElementOf(http.StatusOK, http.StatusCreated), "put secret: %v", out)
		}

		BeforeAll(func() {
			put("first-value")
			DeferCleanup(func() { call(http.MethodDelete, "/v1/secrets/"+name, nil) })

			status, sb := call(http.MethodPost, "/v1/sandboxes", images.createBody(map[string]any{
				"ttl_seconds": 900, "secrets": []string{name},
				"metadata": map[string]string{"journey": "sandbox-secret"},
			}))
			Expect(status).To(Equal(http.StatusCreated), "create sandbox with a secret: %v", sb)
			id, _ = sb["id"].(string)
			Expect(id).ToNot(BeEmpty())
			DeferCleanup(func() { call(http.MethodDelete, "/v1/sandboxes/"+id, nil) })
		})

		It("lists the secret without its value", func() {
			status, out := call(http.MethodGet, "/v1/secrets", nil)
			Expect(status).To(Equal(http.StatusOK))
			raw, err := json.Marshal(out)
			Expect(err).ToNot(HaveOccurred())
			Expect(string(raw)).To(ContainSubstring(name))
			Expect(string(raw)).ToNot(ContainSubstring("first-value"))
		})

		It("reads the secret as an environment variable", func() {
			code, out := run(id, "printenv", name)
			Expect(code).To(Equal(0), "printenv: %s", out)
			Expect(strings.TrimSpace(out)).To(Equal("first-value"))
		})

		It("reads a replaced value on its next command", func() {
			put("second-value")
			code, out := run(id, "printenv", name)
			Expect(code).To(Equal(0), "printenv: %s", out)
			Expect(strings.TrimSpace(out)).To(Equal("second-value"))
		})

		It("refuses a sandbox that names a secret that does not exist", func() {
			status, out := call(http.MethodPost, "/v1/sandboxes", images.createBody(map[string]any{
				"ttl_seconds": 60, "secrets": []string{"JOURNEY_SECRET_THAT_IS_NOT_THERE"},
			}))
			Expect(status).To(Equal(http.StatusBadRequest), "create with a missing secret: %v", out)
		})

		It("stops running commands once the secret is deleted", func() {
			status, out := call(http.MethodDelete, "/v1/secrets/"+name, nil)
			Expect(status).To(BeElementOf(http.StatusOK, http.StatusNoContent), "delete secret: %v", out)

			status, out = call(http.MethodPost, "/v1/sandboxes/"+id+"/executions", map[string]any{"cmd": []string{"true"}, "timeout_ms": 30000})
			Expect(status).To(Equal(http.StatusConflict), "exec after the secret was deleted: %v", out)
		})
	})

	// Pause and Resume on the sandbox page: the files written before the pause are there after.
	Context("a sandbox that is paused and resumed", Ordered, func() {
		var id string

		state := func() string {
			GinkgoHelper()
			status, sb := call(http.MethodGet, "/v1/sandboxes/"+id, nil)
			Expect(status).To(Equal(http.StatusOK), "get sandbox: %v", sb)
			return fmt.Sprint(sb["state"])
		}

		BeforeAll(func() {
			id = create(nil)
			code, out := run(id, "sh", "-c", "echo kept > /workspace/kept.txt")
			Expect(code).To(Equal(0), "write the file: %s", out)
		})

		It("is paused", func() {
			status, out := call(http.MethodPost, "/v1/sandboxes/"+id+"/pause", nil)
			Expect(status).To(BeElementOf(http.StatusOK, http.StatusNoContent), "pause: %v", out)
			Expect(state()).To(Equal("paused"))
		})

		It("runs again with its files after a resume", func() {
			status, out := call(http.MethodPost, "/v1/sandboxes/"+id+"/resume", nil)
			Expect(status).To(BeElementOf(http.StatusOK, http.StatusNoContent), "resume: %v", out)
			Expect(state()).To(Equal("running"))

			code, text := run(id, "cat", "/workspace/kept.txt")
			Expect(code).To(Equal(0), "read the file: %s", text)
			Expect(strings.TrimSpace(text)).To(Equal("kept"))
		})
	})
})
