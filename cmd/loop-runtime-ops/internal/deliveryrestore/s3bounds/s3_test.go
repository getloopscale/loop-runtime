// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package s3bounds

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// listServer answers ListObjectVersions as S3 does: newest first, pages of at most `page`
// entries, continued from KeyMarker and VersionIdMarker. Its versions hold the key and others
// that share it as a prefix.
type listServer struct {
	entries []listEntry // newest first
	page    int
	// noMarker leaves the markers out of a truncated page.
	noMarker bool
	date     time.Time
	requests int
}

type listEntry struct {
	key, id string
	marker  bool
}

func (l *listServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if _, ok := q["versions"]; !ok {
		http.Error(w, "only ListObjectVersions", http.StatusNotImplemented)
		return
	}
	l.requests++
	start := 0
	if km, vm := q.Get("key-marker"), q.Get("version-id-marker"); km != "" {
		for i, e := range l.entries {
			if e.key == km && e.id == vm {
				start = i + 1
			}
		}
	}
	prefix := q.Get("prefix")
	var body strings.Builder
	body.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	n, last := 0, -1
	for i := start; i < len(l.entries) && n < l.page; i++ {
		e := l.entries[i]
		if !strings.HasPrefix(e.key, prefix) {
			continue
		}
		tag := "Version"
		if e.marker {
			tag = "DeleteMarker"
		}
		fmt.Fprintf(&body, `<%s><Key>%s</Key><VersionId>%s</VersionId><LastModified>2026-12-25T10:00:00.000Z</LastModified></%s>`, tag, e.key, e.id, tag)
		n++
		last = i
	}
	truncated := last >= 0 && last < len(l.entries)-1
	fmt.Fprintf(&body, `<IsTruncated>%t</IsTruncated>`, truncated)
	if truncated && !l.noMarker {
		fmt.Fprintf(&body, `<NextKeyMarker>%s</NextKeyMarker><NextVersionIdMarker>%s</NextVersionIdMarker>`, l.entries[last].key, l.entries[last].id)
	}
	body.WriteString(`</ListVersionsResult>`)
	w.Header().Set("Date", l.date.UTC().Format(http.TimeFormat))
	w.Header().Set("Content-Type", "application/xml")
	_, _ = w.Write([]byte(body.String()))
}

func storeOn(t *testing.T, h http.Handler) S3Store {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	client := s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: aws.AnonymousCredentials{},
	})
	return S3Store{Client: client, Bucket: "bounds", Key: "installations/inst-1/restore/bound.json"}
}

const key = "installations/inst-1/restore/bound.json"

func TestVersionsReadsEveryPageOldestFirstForTheKeyAlone(t *testing.T) {
	l := &listServer{page: 2, date: t0, entries: []listEntry{
		{key, "v5", false}, {key + ".bak", "x1", false}, {key, "v4", false},
		{key, "v3", false}, {key, "v2", false}, {key + ".bak", "x0", false}, {key, "v1", false},
	}}
	got, date, err := storeOn(t, l).Versions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != "[{v1 false} {v2 false} {v3 false} {v4 false} {v5 false}]" {
		t.Errorf("versions = %v, want v1 to v5, oldest first, without the other key", got)
	}
	if !date.Equal(t0) {
		t.Errorf("store time = %v, want the Date of the response, %v", date, t0)
	}
	if l.requests != 4 {
		t.Errorf("%d requests, want 4 pages", l.requests)
	}
}

func TestVersionsRefusesATruncatedListingWithoutMarkers(t *testing.T) {
	l := &listServer{page: 1, noMarker: true, date: t0, entries: []listEntry{{key, "v2", false}, {key, "v1", false}}}
	if _, _, err := storeOn(t, l).Versions(context.Background()); err == nil {
		t.Error("a truncated listing without markers was taken as complete")
	}
}

func TestVersionsReturnsADeleteMarkerForTheCallerToRefuse(t *testing.T) {
	l := &listServer{page: 10, date: t0, entries: []listEntry{{key, "dm", true}, {key, "v1", false}}}
	got, _, err := storeOn(t, l).Versions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	marker := false
	for _, v := range got {
		marker = marker || v.DeleteMarker
	}
	if !marker {
		t.Errorf("versions = %v, want the delete marker in them", got)
	}
}

func TestVersionsRefusesAnUnversionedBucket(t *testing.T) {
	l := &listServer{page: 10, date: t0, entries: []listEntry{{key, "null", false}}}
	if _, _, err := storeOn(t, l).Versions(context.Background()); err == nil {
		t.Error("a version without a version id was listed")
	}
}

// Put maps a failed condition to ErrPrecondition, both 412 and the 409 S3 answers to two
// conditional writes at once.
func TestPutMapsAFailedConditionToErrPrecondition(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		code   string
	}{
		"412": {http.StatusPreconditionFailed, "PreconditionFailed"},
		"409": {http.StatusConflict, "ConditionalRequestConflict"},
	} {
		t.Run(name, func(t *testing.T) {
			var sawIfMatch, sawIfNoneMatch string
			st := storeOn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sawIfMatch, sawIfNoneMatch = r.Header.Get("If-Match"), r.Header.Get("If-None-Match")
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(c.status)
				fmt.Fprintf(w, `<Error><Code>%s</Code><Message>no</Message></Error>`, c.code)
			}))
			if err := st.Put(context.Background(), []byte("{}"), `"abc"`); !errors.Is(err, ErrPrecondition) {
				t.Errorf("err = %v, want ErrPrecondition", err)
			}
			if sawIfMatch != `"abc"` {
				t.Errorf("If-Match = %q, want the ETag read", sawIfMatch)
			}
			if err := st.Put(context.Background(), []byte("{}"), ""); !errors.Is(err, ErrPrecondition) {
				t.Errorf("first put: err = %v, want ErrPrecondition", err)
			}
			if sawIfNoneMatch != "*" {
				t.Errorf("If-None-Match = %q, want * for the first version", sawIfNoneMatch)
			}
		})
	}
}

func TestRetainUntilRefusesAVersionNotInComplianceMode(t *testing.T) {
	st := storeOn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<Retention><Mode>GOVERNANCE</Mode><RetainUntilDate>2027-01-01T00:00:00Z</RetainUntilDate></Retention>`))
	}))
	if _, err := st.RetainUntil(context.Background(), "v1"); err == nil {
		t.Error("a version in governance mode was taken as locked")
	}
}
