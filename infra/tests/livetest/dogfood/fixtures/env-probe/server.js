// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors
//
// env-probe: the app the staging validate deploys (journey_app_lifecycle_live_test.go).
//
//   GET /health       {"status":"ok"}; with --health-path=<path> the app answers
//                     there instead and /health is 404 (journey_mcp_platform_live_test.go
//                     deploys it that way to prove the probes use the declared path)
//   GET /env/<NAME>   {"present": bool, "sha256": hex or null} for the variable NAME
//   POST /hook        a webhook receiver (journey_webhooks_live_test.go): logs the
//                     delivery as one JSON line, with its signature, event and
//                     idempotency headers and the body in base64, and answers 200
//   GET /dial?host=<h>&port=<p>[&tls=1]
//                     opens a TCP connection from the app to host:port (and a TLS
//                     handshake with tls=1), sends nothing, closes it, and answers
//                     {"connected": bool, "error": code or null, "ms": number}. The
//                     app lifecycle journey reads what the tenant egress policy lets
//                     an app reach (getloopscale/loop-runtime#665). "ETIMEDOUT" is a
//                     connection the network dropped; "ECONNREFUSED" is one a host
//                     answered and refused.
//   POST /fill?mb=<n> answers 202 with {"pod": <hostname>} and then writes n MiB to
//                     /tmp, one MiB at a time, to show the platform bounds an app's
//                     disk (getloopscale/loop-runtime#671): past the bound the kubelet
//                     evicts the pod
//
// The value of a variable never leaves the process: the caller compares the
// SHA-256 with the one of the value it set. Only names that start with PROBE_
// are answered, so the route says nothing about the platform's own variables.
//
// Every request is one JSON line on stdout, which is what the runtime log
// stream is checked against.
//
// No dependency: node's standard library only.
"use strict";

const http = require("node:http");
const crypto = require("node:crypto");
const net = require("node:net");
const tls = require("node:tls");
const fs = require("node:fs");
const os = require("node:os");

const port = Number(process.env.PORT) || 3000;
const probeName = /^PROBE_[A-Z0-9_]{1,64}$/;
const healthFlag = process.argv.slice(2).find((arg) => arg.startsWith("--health-path="));
const healthPath = healthFlag ? healthFlag.slice("--health-path=".length) : "/health";

function send(res, status, body) {
  res.writeHead(status, { "Content-Type": "application/json", "Cache-Control": "no-store" });
  res.end(JSON.stringify(body));
}

// receiveHook logs a webhook delivery exactly as it arrived, so the journey can check the
// signature against the raw bytes: the body goes to the log in base64.
function receiveHook(req, res, url) {
  const chunks = [];
  let size = 0;
  req.on("data", (chunk) => {
    size += chunk.length;
    if (size <= 64 * 1024) {
      chunks.push(chunk);
    }
  });
  req.on("end", () => {
    if (size > 64 * 1024) {
      return send(res, 413, { error: "body too large" });
    }
    console.log(JSON.stringify({
      msg: "webhook",
      marker: url.searchParams.get("marker"),
      event: req.headers["x-loopscale-event"] || null,
      signature: req.headers["x-loopscale-signature"] || null,
      idempotency_key: req.headers["idempotency-key"] || null,
      body_b64: Buffer.concat(chunks).toString("base64"),
    }));
    send(res, 200, { received: true });
  });
}

// dial answers whether the app can open a connection to host:port. It never sends a byte
// beyond the TLS handshake, and gives up after dialTimeoutMs.
const dialTimeoutMs = 5000;
function dial(res, url) {
  const host = url.searchParams.get("host") || "";
  const port = Number(url.searchParams.get("port"));
  const useTLS = url.searchParams.get("tls") === "1";
  if (!/^[A-Za-z0-9.:-]{1,253}$/.test(host) || !Number.isInteger(port) || port < 1 || port > 65535) {
    return send(res, 400, { error: "host and port are required" });
  }
  const started = Date.now();
  let done = false;
  const finish = (connected, error) => {
    if (done) return;
    done = true;
    clearTimeout(timer);
    socket.destroy();
    send(res, 200, { connected, error, ms: Date.now() - started });
  };
  const socket = useTLS
    ? tls.connect({ host, port, servername: net.isIP(host) ? undefined : host }, () => finish(true, null))
    : net.connect({ host, port }, () => finish(true, null));
  const timer = setTimeout(() => finish(false, "ETIMEDOUT"), dialTimeoutMs);
  socket.on("error", (err) => finish(false, err.code || err.message));
}

// fill writes mb MiB of zeros to /tmp/fill after it answered, so the caller learns which
// pod took the request before the kubelet stops it.
function fill(res, url) {
  const mb = Number(url.searchParams.get("mb"));
  if (!Number.isInteger(mb) || mb < 1 || mb > 4096) {
    return send(res, 400, { error: "mb must be a whole number from 1 to 4096" });
  }
  send(res, 202, { pod: os.hostname(), mb });
  const chunk = Buffer.alloc(1024 * 1024);
  let written = 0;
  const fd = fs.openSync("/tmp/fill", "w");
  const next = () => {
    if (written >= mb) {
      fs.closeSync(fd);
      console.log(JSON.stringify({ msg: "fill done", mb: written }));
      return;
    }
    fs.write(fd, chunk, (err) => {
      if (err) {
        console.log(JSON.stringify({ msg: "fill stopped", mb: written, error: err.code || err.message }));
        fs.closeSync(fd);
        return;
      }
      written += 1;
      setImmediate(next);
    });
  };
  next();
}

const server = http.createServer((req, res) => {
  const url = new URL(req.url, "http://env-probe");
  console.log(JSON.stringify({ msg: "request", method: req.method, path: url.pathname, marker: url.searchParams.get("marker") }));

  if (req.method === "POST" && url.pathname === "/hook") {
    return receiveHook(req, res, url);
  }
  if (req.method === "POST" && url.pathname === "/fill") {
    return fill(res, url);
  }
  if (req.method !== "GET") {
    return send(res, 405, { error: "method not allowed" });
  }
  if (url.pathname === "/dial") {
    return dial(res, url);
  }
  if (url.pathname === healthPath) {
    return send(res, 200, { status: "ok" });
  }
  const match = /^\/env\/([^/]+)$/.exec(url.pathname);
  if (match) {
    if (!probeName.test(match[1])) {
      return send(res, 400, { error: "only PROBE_* variables are answered" });
    }
    const value = process.env[match[1]];
    if (value === undefined) {
      return send(res, 200, { present: false, sha256: null });
    }
    return send(res, 200, { present: true, sha256: crypto.createHash("sha256").update(value).digest("hex") });
  }
  return send(res, 404, { error: "not found" });
});

server.listen(port, "0.0.0.0", () => console.log(JSON.stringify({ msg: "listening", port, health_path: healthPath })));

function shutdown(signal) {
  console.log(JSON.stringify({ msg: "shutdown", signal }));
  server.close(() => process.exit(0));
  setTimeout(() => process.exit(1), 10000).unref();
}
process.on("SIGTERM", () => shutdown("SIGTERM"));
process.on("SIGINT", () => shutdown("SIGINT"));
