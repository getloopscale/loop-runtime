// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Command backend is the app of the kind tests' backend pods, behind the in-flight sidecar
// (routes.Sidecar). It listens on -listen and serves HTTP/1.1 and h2c:
//
//	/       200 and "ok", with the protocol that reached it in X-Proto, the pod in X-Pod and the
//	        router replica that forwarded it in X-Router
//	/echo   200, a JSON object of the Host, X-Forwarded-Host and every X-LoopScale-Route value that reached it
//	/sse    five server-sent events, 200 ms apart, each flushed on its own, with X-Pod and X-Router
//	/ws     a websocket (RFC 6455) that echoes every message until the client closes it
//	/metric {"value": N}, the load KEDA's metrics-api trigger reads; PUT /metric?value=N sets N
//
// With -get it is a probe instead: it sends one GET to the URL and exits 0 when the answer's
// status is -want, 1 when it answers another status, and 2 when it does not answer: refused,
// reset, or silent for 3 s.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8081", "address to listen on")
	get := flag.String("get", "", "probe: the URL to GET")
	want := flag.Int("want", http.StatusOK, "probe: the status the GET must answer")
	flag.Parse()
	if *get != "" {
		os.Exit(probe(*get, *want))
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	// The pod's name, so a test that splits traffic between backends tells who answered.
	pod, err := os.Hostname()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Proto", r.Proto)
		w.Header().Set("X-Pod", pod)
		// The router replica that forwarded the request: Traefik sets X-Forwarded-Server to
		// its hostname, the pod's name.
		w.Header().Set("X-Router", r.Header.Get("X-Forwarded-Server"))
		_, _ = io.WriteString(w, "ok\n")
	})
	// The bytes of the request body that reached the app, so a test tells a body the router
	// delivered whole from one it delivered short or empty.
	mux.HandleFunc("/length", func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("X-Pod", pod)
		w.Header().Set("X-Router", r.Header.Get("X-Forwarded-Server"))
		_, _ = fmt.Fprintf(w, "%d\n", n)
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"host":              r.Host,
			"x_forwarded_host":  r.Header.Get("X-Forwarded-Host"),
			"x_loopscale_route": strings.Join(r.Header.Values("X-LoopScale-Route"), ","),
		})
	})
	mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Pod", pod)
		w.Header().Set("X-Router", r.Header.Get("X-Forwarded-Server"))
		flusher := w.(http.Flusher)
		for i := range 5 {
			_, _ = fmt.Fprintf(w, "data: %d\n\n", i)
			flusher.Flush()
			time.Sleep(200 * time.Millisecond)
		}
	})
	var metric atomic.Int64
	mux.HandleFunc("/metric", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			n, err := strconv.ParseInt(r.URL.Query().Get("value"), 10, 64)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			metric.Store(n)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, "{\"value\": %d}\n", metric.Load())
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			kind, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := conn.WriteMessage(kind, msg); err != nil {
				return
			}
		}
	})
	protocols := &http.Protocols{}
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{Addr: *listen, Handler: mux, Protocols: protocols, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(server.ListenAndServe())
}

func probe(url string, want int) int {
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Get(url)
	if err != nil {
		fmt.Println(err)
		return 2
	}
	_ = resp.Body.Close()
	fmt.Println(resp.Status)
	if resp.StatusCode != want {
		return 1
	}
	return 0
}
