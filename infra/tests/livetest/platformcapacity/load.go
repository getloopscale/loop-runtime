// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// LoadResult is what the apps answered under a step's load, seen from the client: the
// public edge, its routing and the apps behind it.
type LoadResult struct {
	Apps            int           `json:"apps"`
	RequestedRPS    float64       `json:"requested_rps"`
	AchievedRPS     float64       `json:"achieved_rps"`
	Duration        time.Duration `json:"duration"`
	Requests        int64         `json:"requests"`
	Errors          int64         `json:"errors"`
	TransportErrors int64         `json:"transport_errors"`
	// Dropped are the requests the generator could not send on time because MaxInFlight
	// were still waiting. They are not sent late and not counted in Requests.
	Dropped   int64         `json:"dropped"`
	ErrorRate float64       `json:"error_rate"`
	Statuses  map[int]int64 `json:"statuses"`
	Latency   Summary       `json:"latency"`
}

// HTTPLoad sends GET <app URL><Path> to every app in turn, open loop, at a fixed total rate.
type HTTPLoad struct {
	Client      *http.Client
	Path        string
	MaxInFlight int
}

// Drive sends rps requests a second for d, spread evenly over urls, and waits for the
// answers. A request is due at its slot whatever the earlier ones are doing, so a slow
// platform does not slow the generator down; one that finds MaxInFlight requests waiting
// is dropped and counted. Anything but a 2xx, or no answer, is an error.
func (l HTTPLoad) Drive(ctx context.Context, urls []string, rps float64, d time.Duration) LoadResult {
	result := LoadResult{Apps: len(urls), RequestedRPS: rps, Statuses: map[int]int64{}}
	if len(urls) == 0 || rps <= 0 || d <= 0 {
		return result
	}
	inFlight := make(chan struct{}, max(l.MaxInFlight, 1))
	interval := time.Duration(float64(time.Second) / rps)
	var (
		mu        sync.Mutex
		latencies []time.Duration
		wg        sync.WaitGroup
	)
	start := time.Now()
	for i := 0; ; i++ {
		due := start.Add(time.Duration(i) * interval)
		if due.Sub(start) >= d {
			break
		}
		if wait := time.Until(due); wait > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
		}
		if ctx.Err() != nil {
			break
		}
		select {
		case inFlight <- struct{}{}:
		default:
			mu.Lock()
			result.Dropped++
			mu.Unlock()
			continue
		}
		target := strings.TrimRight(urls[i%len(urls)], "/") + l.Path
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-inFlight }()
			sent := time.Now()
			status, err := l.get(ctx, target)
			took := time.Since(sent)
			mu.Lock()
			defer mu.Unlock()
			result.Requests++
			latencies = append(latencies, took)
			switch {
			case err != nil:
				result.Errors++
				result.TransportErrors++
			default:
				result.Statuses[status]++
				if status < 200 || status > 299 {
					result.Errors++
				}
			}
		}()
	}
	wg.Wait()
	result.Duration = time.Since(start)
	result.Latency = Summarize(latencies)
	if result.Requests > 0 {
		result.ErrorRate = float64(result.Errors) / float64(result.Requests)
	}
	if result.Duration > 0 {
		result.AchievedRPS = float64(result.Requests) / result.Duration.Seconds()
	}
	return result
}

func (l HTTPLoad) get(ctx context.Context, target string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	resp, err := l.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	// Drained, so the connection is reused as a browser's would be.
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20)); err != nil {
		return 0, err
	}
	return resp.StatusCode, nil
}
