// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/ports"

	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

type appsOfRelease []string

func (a appsOfRelease) ReleaseRenderInput(context.Context, *db.Release) (manifests.RenderInput, error) {
	in := manifests.RenderInput{}
	for _, name := range a {
		in.Apps = append(in.Apps, manifests.AppManifestInput{Name: name})
	}
	return in, nil
}

var removeWeb = RemoveAppRequest{TenantID: "t1", ProjectID: "shop", Environment: "production", App: "web"}

func codeOf(t *testing.T, err error) string {
	t.Helper()
	var coded *loopruntimeerrors.LoopRuntimeError
	if !errors.As(err, &coded) {
		t.Fatalf("%v is not a coded refusal", err)
	}
	return coded.Code
}

func TestOnlyTheLastAppOfTheActiveReleaseCanBeRemoved(t *testing.T) {
	active := &db.Release{ID: "rel-1"}
	for _, tc := range []struct {
		name string
		apps appsOfRelease
		code string
	}{
		{"the last app", appsOfRelease{"web"}, ""},
		{"an app the release does not run", appsOfRelease{"api"}, loopruntimeerrors.ErrAppNotFound.Code},
		{"one app of several", appsOfRelease{"web", "api"}, loopruntimeerrors.ErrAppNotLast.Code},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewOperatorRemoveApp(OperatorRemoveAppDeps{Render: tc.apps})
			err := r.checkLastApp(context.Background(), removeWeb, active)
			if tc.code == "" {
				if err != nil {
					t.Fatalf("removal of the last app refused: %v", err)
				}
				return
			}
			if got := codeOf(t, err); got != tc.code {
				t.Errorf("refusal %s, want %s: %v", got, tc.code, err)
			}
		})
	}
}

func TestARemovalWithoutARenderIsRefusedAsNotWired(t *testing.T) {
	_, err := NewOperatorRemoveApp(OperatorRemoveAppDeps{}).RemoveApp(context.Background(), removeWeb)
	if !errors.Is(err, errOperatorRemoveAppNotWired) {
		t.Fatalf("got %v, want the not wired refusal", err)
	}
}

// outboxRefusal is how store.deliveryError words a refusal the database raised.
func outboxRefusal(asked removalAsked, dbMessage string, domain error) error {
	return fmt.Errorf("delivery outbox: request %s %s of environment %s: %s: %w",
		ports.DeliveryOperationRemoveApp, asked.operationID, asked.environmentUID, dbMessage, domain)
}

func TestARemovalRefusedWhileAnotherOperationRunsNamesItAndSaysWhatToDo(t *testing.T) {
	asked := removalAsked{operationID: "op-remove", environmentUID: "env-1"}
	dbMessage := "operation op-deploy (deploy) of environment env-1 is running: wait for it to end and ask for the removal again"
	err := removalRefusal(removeWeb, asked, outboxRefusal(asked, dbMessage, ports.ErrDeliveryOperationInFlight))

	if got := codeOf(t, err); got != loopruntimeerrors.ErrOperationInProgress.Code {
		t.Fatalf("refusal %s, want %s", got, loopruntimeerrors.ErrOperationInProgress.Code)
	}
	var coded *loopruntimeerrors.LoopRuntimeError
	errors.As(err, &coded)
	want := `the app "web" of shop/production was not removed: ` + dbMessage
	if coded.Message != want {
		t.Errorf("message\n got %q\nwant %q", coded.Message, want)
	}
	if !errors.Is(err, ports.ErrDeliveryOperationInFlight) {
		t.Error("the outbox's refusal left the chain")
	}
}

func TestEachRefusalOfTheOutboxHasItsOwnAnswer(t *testing.T) {
	asked := removalAsked{operationID: "op-remove", environmentUID: "env-1"}
	for _, tc := range []struct {
		cause error
		code  string
	}{
		{ports.ErrDeliveryRemovalStale, loopruntimeerrors.ErrRemovalStale.Code},
		{ports.ErrDeliveryEnvironmentDeleting, loopruntimeerrors.ErrProjectBeingDeleted.Code},
		{ports.ErrDeliveryEnvironmentRecovering, loopruntimeerrors.ErrEnvironmentRecovering.Code},
	} {
		t.Run(tc.code, func(t *testing.T) {
			err := removalRefusal(removeWeb, asked, outboxRefusal(asked, "refused", tc.cause))
			if got := codeOf(t, err); got != tc.code {
				t.Errorf("refusal %s, want %s: %v", got, tc.code, err)
			}
			if !errors.Is(err, tc.cause) {
				t.Error("the outbox's refusal left the chain")
			}
		})
	}
}

func TestACodedRefusalKeepsItsAnswerAndAnyOtherErrorNamesTheRemoval(t *testing.T) {
	asked := removalAsked{}
	if got := codeOf(t, removalRefusal(removeWeb, asked, loopruntimeerrors.ErrNoActiveRelease)); got != loopruntimeerrors.ErrNoActiveRelease.Code {
		t.Errorf("refusal %s, want %s", got, loopruntimeerrors.ErrNoActiveRelease.Code)
	}
	err := removalRefusal(removeWeb, asked, errors.New("connection reset"))
	var coded *loopruntimeerrors.LoopRuntimeError
	if errors.As(err, &coded) {
		t.Fatalf("an unexpected error became the coded refusal %s", coded.Code)
	}
	if !strings.Contains(err.Error(), `remove app "web" of shop/production`) {
		t.Errorf("error %q does not name the removal", err)
	}
}

func TestTheRemovalDigestNamesTheReleaseAndTheApp(t *testing.T) {
	a, _ := removalRequestDigest("rel-1", "web")
	b, _ := removalRequestDigest("rel-1", "web")
	if a != b {
		t.Fatal("the same removal has two digests")
	}
	for _, other := range [][2]string{{"rel-2", "web"}, {"rel-1", "api"}} {
		if d, _ := removalRequestDigest(other[0], other[1]); d == a {
			t.Errorf("removal of %s from %s has the digest of web from rel-1", other[1], other[0])
		}
	}
}
