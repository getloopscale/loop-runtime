// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Command proof-backend is the app of the operator's kind and EKS proofs, behind the in-flight
// sidecar (routes.NewSidecar). It listens on -listen and serves HTTP/1.1 and h2c:
//
//	/       200, with the protocol that reached it in X-Proto
//	/sse    five server-sent events, 200 ms apart, each flushed on its own
//	/ws     a websocket (RFC 6455) that echoes every message until the client closes it
//	/metric {"value": N}, the load KEDA's metrics-api trigger reads; PUT /metric?value=N sets N
//	/hold   200 after the duration in ?for= (a Go duration, at most 5m), so a request stays open
//
// On SIGTERM it stops accepting connections, lets the requests it holds end within -drain, and
// exits 0. It logs one JSON line when it starts serving and one when SIGTERM arrives, so a proof
// reads the order of events from the pod's log, never by exec.
//
// It is also the proofs' probe, a pod that runs once and exits:
//
//	-get=URL       sends one GET and exits 0 when the answer's status is -want, 1 when it answers
//	               another status, and 2 when it does not answer: refused, reset, or silent for
//	               -timeout.
//	-inflight=IP   reads the requests in flight on the pod at IP the way the cell operator reads
//	               them (routes.Routers.SidecarInFlight), prints {"in_flight": N}, and exits 0, or
//	               prints the error and exits 2.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	corev1 "k8s.io/api/core/v1"

	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// maxHold bounds /hold, so a request a proof forgot never outlives its run by much.
const maxHold = 5 * time.Minute

func main() {
	listen := flag.String("listen", "127.0.0.1:8081", "address to listen on")
	drain := flag.Duration("drain", 0, "on SIGTERM, how long the requests in flight may take to end")
	get := flag.String("get", "", "probe: the URL to GET")
	want := flag.Int("want", http.StatusOK, "probe: the status the GET must answer")
	timeout := flag.Duration("timeout", 3*time.Second, "probe: how long the GET may take")
	inflight := flag.String("inflight", "", "probe: the address of a pod whose sidecar's requests in flight to read")
	flag.Parse()
	switch {
	case *get != "":
		os.Exit(probe(*get, *want, *timeout))
	case *inflight != "":
		os.Exit(readInFlight(*inflight))
	}
	os.Exit(serve(*listen, *drain))
}

func serve(listen string, drain time.Duration) int {
	protocols := &http.Protocols{}
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{Handler: handler(), Protocols: protocols, ReadHeaderTimeout: 10 * time.Second}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		log.Printf("listen on %s: %v", listen, err)
		return 1
	}
	event("serving")
	served := make(chan error, 1)
	go func() { served <- server.Serve(ln) }()
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	select {
	case err := <-served:
		log.Printf("serve: %v", err)
		return 1
	case <-term:
	}
	event("sigterm")
	ctx, cancel := context.WithTimeout(context.Background(), drain)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		log.Printf("the requests in flight did not end within %s: %v", drain, err)
		return 1
	}
	return 0
}

// handler serves the app's paths.
func handler() http.Handler {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Proto", r.Proto)
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("/sse", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for i := range 5 {
			_, _ = fmt.Fprintf(w, "data: %d\n\n", i)
			flusher.Flush()
			time.Sleep(200 * time.Millisecond)
		}
	})
	mux.HandleFunc("/hold", func(w http.ResponseWriter, r *http.Request) {
		d, err := time.ParseDuration(r.URL.Query().Get("for"))
		if err != nil || d < 0 || d > maxHold {
			http.Error(w, fmt.Sprintf("for must be a duration from 0 to %s", maxHold), http.StatusBadRequest)
			return
		}
		select {
		case <-time.After(d):
			_, _ = io.WriteString(w, "held\n")
		case <-r.Context().Done():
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
	return mux
}

// event logs one JSON line with the time it happened, to the millisecond.
func event(name string) {
	line, _ := json.Marshal(map[string]string{"event": name, "at": time.Now().UTC().Format(time.RFC3339Nano)})
	fmt.Println(string(line))
}

func probe(url string, want int, timeout time.Duration) int {
	resp, err := (&http.Client{Timeout: timeout}).Get(url)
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

// readInFlight reads the sidecar of the pod at ip through the operator's own reader. The pod
// it describes carries only what that reader looks at: the address and the sidecar's stats port.
func readInFlight(ip string) int {
	if net.ParseIP(ip) == nil {
		fmt.Printf("%q is not an IP address\n", ip)
		return 2
	}
	pod := corev1.Pod{
		Spec: corev1.PodSpec{InitContainers: []corev1.Container{{
			Name:  routes.SidecarName,
			Ports: []corev1.ContainerPort{{Name: routes.SidecarStatsPortName, ContainerPort: routes.SidecarStatsPort}},
		}}},
		Status: corev1.PodStatus{PodIP: ip},
	}
	n, err := routes.Routers{}.SidecarInFlight(context.Background(), pod)
	if err != nil {
		fmt.Println(err)
		return 2
	}
	line, _ := json.Marshal(map[string]int64{"in_flight": n})
	fmt.Println(string(line))
	return 0
}
