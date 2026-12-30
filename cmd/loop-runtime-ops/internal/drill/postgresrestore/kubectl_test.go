// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package postgresrestore

import (
	"errors"
	"testing"
	"time"
)

const backedUpCluster = `{
  "spec": {
    "imageName": "registry.example/postgresql:19.0",
    "storage": {"size": "5Gi", "storageClass": "gp3"},
    "plugins": [{"name": "barman-cloud.cloudnative-pg.io", "isWALArchiver": true,
                 "parameters": {"barmanObjectName": "platform-postgres", "serverName": "platform-postgres-r1"}}],
    "serviceAccountTemplate": {"metadata": {"annotations": {"eks.amazonaws.com/role-arn": "arn:aws:iam::1:role/pg"}}}
  },
  "status": {"currentPrimary": "platform-postgres-2"}
}`

func TestSourceIsReadFromTheClusterObject(t *testing.T) {
	src, err := sourceFromJSON("platform-postgres", "loop-runtime-data-plane", []byte(backedUpCluster))

	if err != nil {
		t.Fatal(err)
	}
	want := Source{
		Name: "platform-postgres", Namespace: "loop-runtime-data-plane",
		Image: "registry.example/postgresql:19.0", StorageSize: "5Gi", StorageClass: "gp3",
		ObjectStore: "platform-postgres", ServerName: "platform-postgres-r1",
		RoleARN: "arn:aws:iam::1:role/pg", Primary: "platform-postgres-2",
	}
	if src != want {
		t.Errorf("source = %+v\nwant     %+v", src, want)
	}
}

func TestSourceRefusesAClusterWithoutBackups(t *testing.T) {
	_, err := sourceFromJSON("platform-postgres", "ns",
		[]byte(`{"spec": {"imageName": "x"}, "status": {"currentPrimary": "platform-postgres-1"}}`))

	if !errors.Is(err, ErrNotBackedUp) {
		t.Errorf("err = %v, want ErrNotBackedUp", err)
	}
}

func TestLatestCompletedStartPicksTheLatestCompletedBackupOfTheCluster(t *testing.T) {
	lines := "platform-postgres completed 2026-12-29T03:00:05Z\n" +
		"platform-postgres completed 2026-12-30T03:00:04Z\n" +
		"platform-postgres failed 2026-12-30T04:00:00Z\n" +
		"other completed 2026-12-31T03:00:00Z\n" +
		"platform-postgres running \n"
	got, err := latestCompletedStart(lines, "platform-postgres")
	if err != nil || !got.Equal(time.Date(2026, 12, 30, 3, 0, 4, 0, time.UTC)) {
		t.Errorf("latestCompletedStart = %v, %v", got, err)
	}
	if _, err := latestCompletedStart("platform-postgres failed 2026-12-30T04:00:00Z\n", "platform-postgres"); !errors.Is(err, ErrNoBackup) {
		t.Errorf("with no completed backup: err = %v, want ErrNoBackup", err)
	}
}
