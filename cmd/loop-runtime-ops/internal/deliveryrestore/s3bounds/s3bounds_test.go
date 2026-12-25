// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package s3bounds

import (
	"context"
	"crypto/ed25519"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/deliveryrestore"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/deliveryrestore/boundobject"
)

// fakeStore keeps what S3 keeps for one key in a versioned bucket: an append-only list of
// versions, an ETag that is the body's MD5, conditional PUTs on it, and retention from each
// write. beforePut runs inside Put, after the condition was read, as a writer racing in.
type fakeStore struct {
	versions  []fakeVersion
	now       time.Time
	retention time.Duration
	beforePut func()
	puts      int
}

type fakeVersion struct {
	id      string
	body    []byte
	until   time.Time
	deleted bool
	marker  bool
}

func etagOf(body []byte) string { s := md5.Sum(body); return hex.EncodeToString(s[:]) }

func (s *fakeStore) current() *fakeVersion {
	for i := len(s.versions) - 1; i >= 0; i-- {
		if !s.versions[i].deleted {
			return &s.versions[i]
		}
	}
	return nil
}

func (s *fakeStore) Current(context.Context) ([]byte, string, error) {
	c := s.current()
	if c == nil || c.marker {
		return nil, "", ErrNoObject
	}
	return c.body, etagOf(c.body), nil
}

func (s *fakeStore) Put(_ context.Context, body []byte, etag string) error {
	if s.beforePut != nil {
		f := s.beforePut
		s.beforePut = nil
		f()
	}
	c := s.current()
	switch {
	case etag == "" && c != nil && !c.marker:
		return ErrPrecondition
	case etag != "" && (c == nil || c.marker || etagOf(c.body) != etag):
		return ErrPrecondition
	}
	s.puts++
	s.versions = append(s.versions, fakeVersion{id: fmt.Sprintf("v%d", len(s.versions)+1), body: body, until: s.now.Add(s.retention)})
	return nil
}

func (s *fakeStore) Versions(context.Context) ([]Listed, time.Time, error) {
	var out []Listed
	for _, v := range s.versions {
		if !v.deleted {
			out = append(out, Listed{VersionID: v.id, DeleteMarker: v.marker})
		}
	}
	return out, s.now, nil
}

func (s *fakeStore) find(id string) (*fakeVersion, error) {
	for i := range s.versions {
		if s.versions[i].id == id && !s.versions[i].deleted {
			return &s.versions[i], nil
		}
	}
	return nil, fmt.Errorf("no version %s", id)
}

func (s *fakeStore) Version(_ context.Context, id string) ([]byte, error) {
	v, err := s.find(id)
	if err != nil {
		return nil, err
	}
	return v.body, nil
}

func (s *fakeStore) RetainUntil(_ context.Context, id string) (time.Time, error) {
	v, err := s.find(id)
	if err != nil {
		return time.Time{}, err
	}
	return v.until, nil
}

var t0 = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

type fixture struct {
	store *fakeStore
	b     Bounds
	seq   int64
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeStore{now: t0, retention: 7 * 24 * time.Hour}
	return &fixture{store: s, b: Bounds{Store: s, Installation: "inst-1", Key: pub, Signer: priv, Now: func() time.Time { return s.now }}}
}

// bound puts a bound the way the writer does, conditional on the current version.
func (f *fixture) bound(t *testing.T, timeline uint32, lsn uint64, timelines ...uint32) {
	t.Helper()
	f.seq++
	f.writeBound(t, f.store, timeline, lsn, timelines...)
}

func (f *fixture) writeBound(t *testing.T, store Store, timeline uint32, lsn uint64, timelines ...uint32) {
	t.Helper()
	if len(timelines) == 0 {
		timelines = []uint32{timeline}
	}
	body, err := boundobject.Sign(boundobject.Content{
		Schema: boundobject.Schema, Installation: "inst-1", Kind: boundobject.KindBound, Generation: 1,
		Sequence: f.seq, IssuedAt: f.b.Now(), Timeline: timeline, LSN: boundobject.FormatLSN(lsn), Timelines: timelines,
	}, f.b.Signer)
	if err != nil {
		t.Fatal(err)
	}
	_, etag, err := store.Current(context.Background())
	if errors.Is(err, ErrNoObject) {
		etag = ""
	} else if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), body, etag); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) versions(t *testing.T) []deliveryrestore.Version {
	t.Helper()
	vs, err := f.b.Versions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return vs
}

func TestFenceCopiesTheBoundItFencesAndListsOldestFirst(t *testing.T) {
	f := newFixture(t)
	f.bound(t, 1, 0x100, 1)
	f.store.now = t0.Add(time.Hour)
	f.bound(t, 1, 0x200, 1)
	if err := f.b.Fence(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	got := f.versions(t)
	want := []deliveryrestore.Version{
		{Position: deliveryrestore.Position{Timeline: 1, LSN: 0x100}, Locked: true, Timelines: []uint32{1}},
		{Position: deliveryrestore.Position{Timeline: 1, LSN: 0x200}, Locked: true, Timelines: []uint32{1}},
		{Position: deliveryrestore.Position{Timeline: 1, LSN: 0x200}, Fence: true, Locked: true, Timelines: []uint32{1}},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("versions = %v, want %v", got, want)
	}
}

// A writer that puts a bound between the fence's GET and its PUT makes the PUT fail its
// condition; the fence reads again and lands over the new bound.
func TestFenceThatRacesABoundReadsAgain(t *testing.T) {
	f := newFixture(t)
	f.bound(t, 1, 0x100, 1)
	f.store.beforePut = func() { f.bound(t, 1, 0x300, 1) }
	if err := f.b.Fence(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	vs := f.versions(t)
	last := vs[len(vs)-1]
	if len(vs) != 3 || !last.Fence || last.Position.LSN != 0x300 {
		t.Errorf("versions = %v, want the fence last, over the bound at 0x300", vs)
	}
}

// A writer conditioned on the bound it read finds the fence and cannot land.
func TestBoundPutAfterTheFenceFailsItsCondition(t *testing.T) {
	f := newFixture(t)
	f.bound(t, 1, 0x100, 1)
	_, etag, _ := f.store.Current(context.Background())
	if err := f.b.Fence(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Put(context.Background(), []byte("late bound"), etag); !errors.Is(err, ErrPrecondition) {
		t.Errorf("a PUT conditioned on the fenced bound: err = %v, want ErrPrecondition", err)
	}
}

func TestFenceOfTheSameGenerationIsKeptAndANewerOneRefused(t *testing.T) {
	f := newFixture(t)
	f.bound(t, 1, 0x100, 1)
	if err := f.b.Fence(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	if err := f.b.Fence(context.Background(), 7); err != nil {
		t.Fatalf("a second try of the same restore: %v", err)
	}
	if f.store.puts != 2 {
		t.Errorf("%d puts, want 2: the retry must keep the fence it finds", f.store.puts)
	}
	if err := f.b.Fence(context.Background(), 6); !errors.Is(err, ErrNewerRestore) {
		t.Errorf("an older restore over a newer fence: err = %v, want ErrNewerRestore", err)
	}
	if err := f.b.Fence(context.Background(), 8); err != nil {
		t.Errorf("a later restore over an earlier fence: %v", err)
	}
}

func TestFenceOfAnEmptyObjectStopsTheFirstBound(t *testing.T) {
	f := newFixture(t)
	if err := f.b.Fence(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Put(context.Background(), []byte("first bound"), ""); !errors.Is(err, ErrPrecondition) {
		t.Errorf("a first bound after the fence: err = %v, want ErrPrecondition", err)
	}
	vs := f.versions(t)
	if len(vs) != 1 || !vs[0].Fence {
		t.Errorf("versions = %v, want one fence", vs)
	}
}

func TestFenceGivesUpWhenTheObjectKeepsChanging(t *testing.T) {
	f := newFixture(t)
	f.bound(t, 1, 0x100, 1)
	var race func()
	n := uint64(0x200)
	race = func() { n += 0x100; f.bound(t, 1, n, 1); f.store.beforePut = race }
	f.store.beforePut = race
	if err := f.b.Fence(context.Background(), 7); err == nil {
		t.Error("a fence that never landed returned no error")
	}
}

func TestVersionOutOfRetentionIsNotLocked(t *testing.T) {
	f := newFixture(t)
	f.bound(t, 1, 0x100, 1)
	f.store.now = t0.Add(7*24*time.Hour + time.Second)
	f.bound(t, 1, 0x200, 1)
	vs := f.versions(t)
	if vs[0].Locked || !vs[1].Locked {
		t.Errorf("versions = %v, want the first out of retention and the second in it", vs)
	}
}

func TestListingWithADeleteMarkerIsAnError(t *testing.T) {
	f := newFixture(t)
	f.bound(t, 1, 0x100, 1)
	f.store.versions = append(f.store.versions, fakeVersion{id: "dm", marker: true})
	if _, err := f.b.Versions(context.Background()); err == nil {
		t.Error("a delete marker was listed without an error")
	}
}

// A version that does not verify, or whose sequence does not grow, comes back with no
// position, and Begin judges it incomplete.
func TestVersionThatDoesNotVerifyHasNoPosition(t *testing.T) {
	for name, tamper := range map[string]func(f *fixture){
		"a bad body": func(f *fixture) { f.store.versions[1].body = []byte("{}") },
		"a sequence that does not grow": func(f *fixture) {
			f.store.versions[1].body = f.store.versions[0].body
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.bound(t, 1, 0x100, 1)
			f.bound(t, 1, 0x200, 1)
			tamper(f)
			vs := f.versions(t)
			if vs[1].Position != (deliveryrestore.Position{}) || vs[1].Fence {
				t.Errorf("versions = %v, want the second with no position", vs)
			}
			res, err := deliveryrestore.Begin(context.Background(), deliveryrestore.Procedure{
				Bounds: f.b, Database: endAt{deliveryrestore.Position{Timeline: 1, LSN: 0x300}}, Generation: 7,
			})
			if err != nil || res.HistoryComplete {
				t.Errorf("Begin = %+v, %v: want an incomplete history", res, err)
			}
		})
	}
}

// After a failover whose old bounds expired, the bounds that are left carry the old timeline,
// and Begin judges the restore incomplete (the counterexample of Codex review round 2 of #1551).
func TestRestoreOverTheStoreAfterAFailoverIsIncomplete(t *testing.T) {
	f := newFixture(t)
	f.bound(t, 1, 0x500, 1)
	f.store.now = t0.Add(8 * 24 * time.Hour)
	f.bound(t, 2, 0x600, 1, 2)
	f.store.versions[0].deleted = true
	res, err := deliveryrestore.Begin(context.Background(), deliveryrestore.Procedure{
		Bounds: f.b, Database: endAt{deliveryrestore.Position{Timeline: 2, LSN: 0x600}}, Generation: 7,
	})
	if err != nil || res.HistoryComplete {
		t.Errorf("Begin = %+v, %v: want an incomplete history", res, err)
	}
}

type endAt struct{ end deliveryrestore.Position }

func (e endAt) ReplayEnd(context.Context) (deliveryrestore.Position, error) { return e.end, nil }
func (endAt) BeginRestore(context.Context, int64, bool) error               { return nil }
