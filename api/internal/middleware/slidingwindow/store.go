// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package slidingwindow

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// DefaultStoreTimeout bounds one round trip to the store. The store sits next to
// the API (ElastiCache in the same VPC, the emulator on the staging host) and
// answers in about a millisecond, and every request waits on this call, so a
// store that takes longer is treated as down for that request.
const DefaultStoreTimeout = 100 * time.Millisecond

// StoreOptions tunes a Store.
type StoreOptions struct {
	// Prefix starts every key the store writes. Empty means "loop-runtime-api:ratelimit".
	Prefix string
	// Timeout bounds one round trip; zero means DefaultStoreTimeout.
	Timeout time.Duration
	// OnError is told about every call the store failed, with the name of the
	// counter, before that request is counted in process memory instead. nil
	// ignores them.
	OnError func(name string, err error)
}

// Store keeps sliding-window counts in a Redis or Valkey server that every
// replica of the API reaches, so the replicas admit the configured limit in
// total and not once each (#430).
//
// Each count lives in one key per fixed window, named after the window's index
// since the Unix epoch, so replicas agree on the windows as long as their clocks
// agree to well under a window. A check reads the current and the previous
// window and weighs the previous one by how much of it the trailing window still
// covers, the same arithmetic as Counter. One Lua script does the read and the
// increment, so two replicas never both admit the last request.
//
// When the store fails or does not answer within Timeout, the request is counted
// by a Counter in process memory, which is what every replica did before the
// store existed: the limit gets looser by the number of replicas, and nobody is
// refused because the store is down. OnError hears about it.
type Store struct {
	client  redis.Scripter
	prefix  string
	timeout time.Duration
	onError func(name string, err error)
}

// NewStore returns a Store over client.
func NewStore(client redis.Scripter, opts StoreOptions) *Store {
	s := &Store{client: client, prefix: opts.Prefix, timeout: opts.Timeout, onError: opts.OnError}
	if s.prefix == "" {
		s.prefix = "loop-runtime-api:ratelimit"
	}
	if s.timeout <= 0 {
		s.timeout = DefaultStoreTimeout
	}
	return s
}

// Counter is the Factory of counters kept in the store.
func (s *Store) Counter(name string, limit int, window time.Duration, now func() time.Time) Limiter {
	if now == nil {
		now = time.Now
	}
	return &storeCounter{
		store:  s,
		name:   name,
		limit:  limit,
		window: window,
		now:    now,
		local:  New(limit, window, now),
	}
}

// slidingWindowScript reads the count of the current and the previous window,
// refuses when their weighted sum has reached the limit and otherwise, when
// asked to take, adds one to the current window.
//
// KEYS[1] current window, KEYS[2] previous window.
// ARGV[1] limit, ARGV[2] weight of the previous window, ARGV[3] TTL in
// milliseconds, ARGV[4] "1" to take a request and "0" to only check.
// Returns {admitted (1 or 0), current count before this request, previous count}.
var slidingWindowScript = redis.NewScript(`
local current = tonumber(redis.call('GET', KEYS[1]) or '0')
local previous = tonumber(redis.call('GET', KEYS[2]) or '0')
if previous * tonumber(ARGV[2]) + current >= tonumber(ARGV[1]) then
  return {0, current, previous}
end
if ARGV[4] == '1' then
  redis.call('INCR', KEYS[1])
  redis.call('PEXPIRE', KEYS[1], ARGV[3])
end
return {1, current, previous}
`)

type storeCounter struct {
	store  *Store
	name   string
	limit  int
	window time.Duration
	now    func() time.Time
	// local counts the requests the store could not.
	local *Counter
}

func (c *storeCounter) Take(key string) Decision {
	d, err := c.eval(key, true)
	if err != nil {
		c.failed(err)
		return c.local.Take(key)
	}
	return d
}

func (c *storeCounter) Allow(key string) (bool, time.Duration) {
	d := c.Take(key)
	if d.Allowed {
		return true, 0
	}
	return false, d.Reset
}

func (c *storeCounter) Exhausted(key string) (bool, time.Duration) {
	d, err := c.eval(key, false)
	if err != nil {
		c.failed(err)
		return c.local.Exhausted(key)
	}
	if d.Allowed {
		return false, 0
	}
	return true, d.Reset
}

func (c *storeCounter) Limit() int            { return c.limit }
func (c *storeCounter) Window() time.Duration { return c.window }

func (c *storeCounter) failed(err error) {
	if c.store.onError != nil {
		c.store.onError(c.name, err)
	}
}

func (c *storeCounter) eval(key string, take bool) (Decision, error) {
	now := c.now()
	index := now.UnixNano() / c.window.Nanoseconds()
	intoWindow := time.Duration(now.UnixNano() - index*c.window.Nanoseconds())
	weight := math.Max(0, 1-intoWindow.Seconds()/c.window.Seconds())
	reset := c.window - intoWindow

	base := c.store.prefix + ":" + c.name + ":" + key + ":"
	keys := []string{base + strconv.FormatInt(index, 10), base + strconv.FormatInt(index-1, 10)}
	// The current window's key is read as the previous one during the next
	// window, so it must outlive two windows.
	ttl := (2*c.window + time.Second).Milliseconds()
	takeArg := "0"
	if take {
		takeArg = "1"
	}

	ctx, cancel := context.WithTimeout(context.Background(), c.store.timeout)
	defer cancel()
	raw, err := slidingWindowScript.Run(ctx, c.store.client, keys,
		c.limit, strconv.FormatFloat(weight, 'f', -1, 64), ttl, takeArg).Int64Slice()
	if err != nil {
		return Decision{}, fmt.Errorf("rate limit store, counter %s: %w", c.name, err)
	}
	if len(raw) != 3 {
		return Decision{}, fmt.Errorf("rate limit store, counter %s: script returned %d values, want 3", c.name, len(raw))
	}
	weighted := float64(raw[2])*weight + float64(raw[1])
	if raw[0] != 1 {
		return Decision{Reset: reset}, nil
	}
	remaining := int(math.Floor(float64(c.limit) - weighted))
	if take {
		remaining--
	}
	return Decision{Allowed: true, Remaining: max(0, remaining), Reset: reset}, nil
}
