// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// promtailProbe is what awaitPromtailRead observes of a Promtail container: its /metrics body,
// whether it still runs, and its log, which the failure carries.
type promtailProbe struct {
	metrics func() (string, error)
	running func() (bool, error)
	logs    func() string
}

// awaitPromtailRead waits until Promtail has read every byte of the file at path and its
// pipeline produced what settled looks for, and returns its metrics at that point.
//
// It waits on Promtail's own account of the file, promtail_read_bytes_total reaching
// promtail_file_bytes_total, and not on a series the pipeline should produce: a pipeline that
// drops the line is then an assertion failure with the metrics in hand, not a timeout. It stops
// at once when the container exits, with its log, since a Promtail that could not start (a
// watcher it could not create, a config it refused) never serves the metrics a poll waits for.
//
// The tailer records the bytes it read before the pipeline has run on the last line, so once
// the file is read the pipeline gets pipelineLag to show what settled wants; past it, the
// pipeline dropped the line and the failure says so.
func awaitPromtailRead(p promtailProbe, path string, settled func(metrics string) bool, within, pipelineLag, every time.Duration) (string, error) {
	var last string
	var lastErr error
	var readAt time.Time
	for deadline := time.Now().Add(within); ; time.Sleep(every) {
		up, err := p.running()
		if err != nil {
			return "", fmt.Errorf("inspect the Promtail container: %w", err)
		}
		if !up {
			return "", fmt.Errorf("Promtail exited before it read %s; its log:\n%s", path, p.logs())
		}
		if body, err := p.metrics(); err != nil {
			lastErr = err
		} else {
			last, lastErr = body, nil
			read, readOK := fileSeries(body, "promtail_read_bytes_total", path)
			size, sizeOK := fileSeries(body, "promtail_file_bytes_total", path)
			if readOK && sizeOK && size > 0 && read >= size {
				if settled(body) {
					return body, nil
				}
				if readAt.IsZero() {
					readAt = time.Now()
				} else if time.Since(readAt) > pipelineLag {
					return body, fmt.Errorf("Promtail read all of %s, and %s later its pipeline still shows none of what the test waits for", path, pipelineLag)
				}
			}
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("Promtail did not read all of %s within %s (last metrics error: %v); its file series:\n%s\nits log:\n%s",
				path, within, lastErr, promtailFileSeries(last), p.logs())
		}
	}
}

// fileSeries reads the value of a Promtail per-file series for path.
func fileSeries(metrics, name, path string) (float64, bool) {
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + `\{[^}]*path="` + regexp.QuoteMeta(path) + `"[^}]*\} (\S+)$`)
	m := re.FindStringSubmatch(metrics)
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	return v, err == nil
}

func promtailFileSeries(metrics string) string {
	var kept []string
	for _, line := range strings.Split(metrics, "\n") {
		if strings.HasPrefix(line, "promtail_read_bytes_total") || strings.HasPrefix(line, "promtail_file_bytes_total") ||
			strings.HasPrefix(line, "promtail_targets_active_total") || strings.HasPrefix(line, "promtail_files_active_total") {
			kept = append(kept, line)
		}
	}
	if len(kept) == 0 {
		return "(none)"
	}
	return strings.Join(kept, "\n")
}

// fakePromtail serves the metrics of a Promtail that starts after startAfter polls, reads the
// file over readPolls polls, and may exit instead.
type fakePromtail struct {
	polls, startAfter, readPolls, exitAt int
	size                                 int
}

func (f *fakePromtail) probe() promtailProbe {
	return promtailProbe{
		running: func() (bool, error) { f.polls++; return f.exitAt == 0 || f.polls < f.exitAt, nil },
		metrics: func() (string, error) {
			if f.polls <= f.startAfter {
				return "", errors.New("connection refused")
			}
			read := f.size * min(f.polls-f.startAfter, f.readPolls) / f.readPolls
			return fmt.Sprintf("promtail_file_bytes_total{path=\"/work/pod.log\"} %d\npromtail_read_bytes_total{path=\"/work/pod.log\"} %d\n", f.size, read), nil
		},
		logs: func() string { return "level=error msg=\"failed to create new watcher\" err=\"too many open files\"" },
	}
}

// A Promtail that starts late and reads slowly is waited for until the last byte, and not a
// poll longer.
func TestAwaitPromtailReadWaitsForTheLastByteOfALateStart(t *testing.T) {
	f := &fakePromtail{startAfter: 5, readPolls: 4, size: 4096}
	if _, err := awaitPromtailRead(f.probe(), "/work/pod.log", always, time.Minute, time.Second, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if f.polls != 9 {
		t.Errorf("returned after %d polls, want 9: 5 before it serves metrics, 4 to read the file", f.polls)
	}
}

// A Promtail that exits is reported at once with its log, not after the whole wait.
func TestAwaitPromtailReadStopsWhenPromtailExits(t *testing.T) {
	f := &fakePromtail{startAfter: 1000, readPolls: 1, size: 1, exitAt: 3}
	start := time.Now()
	_, err := awaitPromtailRead(f.probe(), "/work/pod.log", always, time.Minute, time.Second, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "exited") || !strings.Contains(err.Error(), "failed to create new watcher") {
		t.Fatalf("err = %v, want the exit with Promtail's log", err)
	}
	if waited := time.Since(start); waited > time.Second {
		t.Errorf("waited %s for a Promtail that had exited", waited)
	}
}

// A Promtail that never finishes the file times out with its file series and its log.
func TestAwaitPromtailReadTimesOutWithWhatPromtailRead(t *testing.T) {
	f := &fakePromtail{startAfter: 0, readPolls: 1 << 30, size: 4096}
	_, err := awaitPromtailRead(f.probe(), "/work/pod.log", always, 20*time.Millisecond, time.Second, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), `promtail_file_bytes_total{path="/work/pod.log"} 4096`) ||
		!strings.Contains(err.Error(), "its log:") {
		t.Fatalf("err = %v, want the file series and the log", err)
	}
}

func always(string) bool { return true }

// The pipeline's series may trail the read position by a moment, and is waited for; a pipeline
// that never produces it fails as a dropped line once the file is read, not as a timeout.
func TestAwaitPromtailReadGivesThePipelineAMomentAfterTheLastByte(t *testing.T) {
	f := &fakePromtail{readPolls: 1, size: 10}
	polls := 0
	lagging := func(string) bool { polls++; return polls > 3 }
	if _, err := awaitPromtailRead(f.probe(), "/work/pod.log", lagging, time.Minute, time.Second, time.Millisecond); err != nil {
		t.Fatalf("a pipeline three polls behind the read: %v", err)
	}
	never := func(string) bool { return false }
	_, err := awaitPromtailRead((&fakePromtail{readPolls: 1, size: 10}).probe(), "/work/pod.log", never, time.Minute, 20*time.Millisecond, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "pipeline still shows none") {
		t.Fatalf("err = %v, want the dropped line named", err)
	}
}
