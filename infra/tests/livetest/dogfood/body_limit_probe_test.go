// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
