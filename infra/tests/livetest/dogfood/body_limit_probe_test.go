// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"
)

func TestProbeBodySize_SendsTheBodyAndReadsWhatArrived(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/size" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		n, _ := io.Copy(io.Discard, r.Body)
		_, _ = fmt.Fprintf(w, `{"bytes":%d}`, n)
	}))
	defer app.Close()

	got, err := ProbeBodySize(context.Background(), app.Client(), app.URL, 1<<20)
	if err != nil || got != 1<<20 {
		t.Fatalf("ProbeBodySize = %d, %v; want %d", got, err, 1<<20)
	}
}

func TestProbeBodySize_NamesARefusal(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
	}))
	defer app.Close()

	if _, err := ProbeBodySize(context.Background(), app.Client(), app.URL, 10); err == nil {
		t.Fatal("a 413 was read as a body that arrived")
	}
}

// An edge that refuses on the announced length, as Traefik's buffering middleware does: it
// answers 413 before reading the body, so the probe gets the status after sending a little.
func TestProbeOversizedBody_ReadsTheEdgesRefusalWithoutSendingTheWholeBody(t *testing.T) {
	var announced int64
	edge := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		announced = r.ContentLength
		if r.ContentLength > 500<<20 {
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer edge.Close()

	start := time.Now()
	status, err := ProbeOversizedBody(context.Background(), edge.URL, "/size", 600<<20, edge.Client().Transport.(*http.Transport).TLSClientConfig)
	if err != nil {
		t.Fatalf("ProbeOversizedBody: %v", err)
	}
	if status != http.StatusRequestEntityTooLarge || announced != 600<<20 {
		t.Fatalf("status %d for an announced %d bytes", status, announced)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("the probe sent the whole body instead of reading the early refusal")
	}
}

// A hop that reads the whole body before it passes the request on, as the emulator's load
// balancer in front of staging's cells does: the refusal comes only after the client has sent
// everything it announced, so a probe that stops sending waits for an answer that never comes.
func TestProbeOversizedBody_ReadsTheRefusalOfAnEdgeThatBuffersTheBody(t *testing.T) {
	const claimed = 8 << 20
	var received int64
	edge := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusRequestEntityTooLarge)
	}))
	defer edge.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	status, err := ProbeOversizedBody(ctx, edge.URL, "/size", claimed, edge.Client().Transport.(*http.Transport).TLSClientConfig)
	if err != nil {
		t.Fatalf("ProbeOversizedBody: %v", err)
	}
	if status != http.StatusRequestEntityTooLarge || received != claimed {
		t.Fatalf("status %d after the edge read %d of %d bytes", status, received, claimed)
	}
}

func TestProbeStream_TimesEachEvent(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		events, _ := strconv.Atoi(r.URL.Query().Get("events"))
		gap, _ := strconv.Atoi(r.URL.Query().Get("gap_ms"))
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < events; i++ {
			if i > 0 {
				time.Sleep(time.Duration(gap) * time.Millisecond)
			}
			_, _ = fmt.Fprintf(w, "data: {\"event\":%d}\n\n", i)
			w.(http.Flusher).Flush()
		}
	}))
	defer app.Close()

	got, err := ProbeStream(context.Background(), app.Client(), app.URL, 3, 300*time.Millisecond)
	if err != nil {
		t.Fatalf("ProbeStream: %v", err)
	}
	if got.Events != 3 || got.First >= 300*time.Millisecond || got.Last < 600*time.Millisecond {
		t.Fatalf("timing %+v: want 3 events, the first before 300ms and the last after 600ms", got)
	}
}

// A proxy that holds the response delivers every event at once, at the end.
func TestProbeStream_SeesABufferedResponse(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(600 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"event\":0}\n\ndata: {\"event\":1}\n\ndata: {\"event\":2}\n\n")
	}))
	defer app.Close()

	got, err := ProbeStream(context.Background(), app.Client(), app.URL, 3, 300*time.Millisecond)
	if err != nil {
		t.Fatalf("ProbeStream: %v", err)
	}
	if got.First < 600*time.Millisecond || got.Last-got.First > 100*time.Millisecond {
		t.Fatalf("timing %+v: the events of a held response arrive together at the end", got)
	}
}

// The journey reads the body cap as the cell stored it. A Middleware applied before the
// cell's CRD knew disableResponseBuffer has no such field, and the response is buffered.
func TestAppBodyLimit_ReadsTheMiddlewareAsTheCellStoredIt(t *testing.T) {
	var asked [][]string
	kubectl := func(_ context.Context, args ...string) (string, error) {
		asked = append(asked, args)
		if args[1] == "cell-0" {
			return "", errors.New(`Error from server (NotFound): middlewares.traefik.io "shop-api-body-limit" not found`)
		}
		return `{"spec":{"buffering":{"maxRequestBodyBytes":33554432,"disableResponseBuffer":true}}}`, nil
	}
	got, cell, err := AppBodyLimit(context.Background(), kubectl, []string{"cell-0", "cell-1"}, "tn-shop-production", "shop-api")
	if err != nil {
		t.Fatalf("AppBodyLimit: %v", err)
	}
	if cell != "cell-1" || got.MaxRequestBodyBytes != 32<<20 || !got.DisableResponseBuffer || got.DisableRequestBuffer {
		t.Fatalf("read %+v on %s; want 32 MiB with the response streamed, on cell-1", got, cell)
	}
	want := []string{"--context", "cell-1", "-n", "tn-shop-production", "get", "middlewares.traefik.io", "shop-api-body-limit", "-o", "json"}
	if !slices.Equal(asked[len(asked)-1], want) {
		t.Errorf("asked %v, want %v", asked[len(asked)-1], want)
	}
}

func TestAppBodyLimit_ReadsAMissingFieldAsBuffered(t *testing.T) {
	kubectl := func(context.Context, ...string) (string, error) {
		return `{"spec":{"buffering":{"maxRequestBodyBytes":33554432}}}`, nil
	}
	got, _, err := AppBodyLimit(context.Background(), kubectl, []string{"cell-0"}, "ns", "shop-api")
	if err != nil || got.DisableResponseBuffer {
		t.Fatalf("a Middleware without the field read as %+v, %v; want the response buffered", got, err)
	}
}

func TestAppBodyLimit_FailsWhenNoCellHasIt(t *testing.T) {
	kubectl := func(context.Context, ...string) (string, error) { return "", errors.New("NotFound") }
	if _, _, err := AppBodyLimit(context.Background(), kubectl, []string{"cell-0", "cell-1"}, "ns", "shop-api"); err == nil {
		t.Fatal("no cell has the Middleware and AppBodyLimit succeeded")
	}
}
