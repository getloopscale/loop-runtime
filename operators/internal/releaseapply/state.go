// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package releaseapply is the cell operator's state machine for an EnvironmentRelease
// (§6.2 and §6.3 of the operator design).
//
// The first step of every revision is on record before any effect: the operator writes
// its finalizer into metadata.finalizers and the intent to apply the revision into
// status.intent, each by a write conditional on the release's resourceVersion, and starts
// the revision's effects only on a later read that shows both. A crash between any two of
// these steps leaves either nothing of the revision applied, or an intent the next leader
// reads back and resumes.
//
// The intent follows the order of the delivery protocol (§4.3): revisions are ordered by
// (epoch, revision). A spec at a higher key replaces the intent and drops every observation
// of the previous revision, so the previous revision's readiness can never be reported for
// the new one. A spec at a lower key, or the same key with another snapshot, is refused
// with a Stalled condition and no effect; the admission policy already refuses both.
package releaseapply

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// Reasons of the release's conditions. They are a contract with the CLI and the console,
// which show them.
const (
	// ReasonRevisionAccepted: the intent of a new revision is on record; nothing of it is
	// certified yet.
	ReasonRevisionAccepted = "RevisionAccepted"
	// ReasonRevisionRegressed: the spec names a revision lower than the intent's.
	ReasonRevisionRegressed = "RevisionRegressed"
	// ReasonSnapshotChanged: the spec names the intent's revision with another snapshot.
	ReasonSnapshotChanged = "SnapshotChanged"
	// ReasonGenerationChanged: the spec's generation is not the one the status was computed
	// from.
	ReasonGenerationChanged = "GenerationChanged"
	// ReasonComponentsNotReady: at least one component is not Ready for the revision.
	ReasonComponentsNotReady = "ComponentsNotReady"
	// ReasonNoComponents: the revision declares no component and none is observed.
	ReasonNoComponents = "NoComponents"
	// ReasonAllComponentsReady: every declared component is Ready for the revision.
	ReasonAllComponentsReady = "AllComponentsReady"
	// ReasonAllComponentsCertified: every declared component is Paused for the revision: the
	// revision pauses them, and the pause of each is certified (health.StatusPaused).
	ReasonAllComponentsCertified = cellapi.ReadyReasonAllComponentsCertified
	// ReasonEmpty: the revision holds no root at all (the removal of the environment's last
	// app), and the status is its intent's: there is nothing of it to bring up.
	ReasonEmpty = "Empty"
	// ReasonDeleting: the release is being deleted.
	ReasonDeleting = "Deleting"
	// ReasonDeferredWriteRefused: the objects the revision defers on a root it shares with the
	// confirmed revision cannot be written, so it could not be confirmed once activated.
	ReasonDeferredWriteRefused = "DeferredWriteRefused"
)

// SnapshotDigest is the hex SHA-256 of a snapshot's canonical bytes, the digest the agent
// acknowledges.
func SnapshotDigest(canonical []byte) string {
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

// IntentOf is the intent the release's spec asks for. Its digest is the canonical bytes',
// in the encoding the snapshot's bytes name, so an intent recorded over one encoding holds
// the same content in the other. A snapshot that does not decode has no intent.
func IntentOf(r *loopruntimev1.EnvironmentRelease) (loopruntimev1.ReleaseIntent, error) {
	digest, err := cellapi.StoredSnapshotDigest(r.Spec.Snapshot)
	if err != nil {
		return loopruntimev1.ReleaseIntent{}, err
	}
	return loopruntimev1.ReleaseIntent{
		Epoch:          r.Spec.Epoch,
		Revision:       r.Spec.Revision,
		Generation:     r.Generation,
		SnapshotDigest: digest,
	}, nil
}

// compareKey orders two intents by (epoch, revision).
func compareKey(a, b loopruntimev1.ReleaseIntent) int {
	switch {
	case a.Epoch != b.Epoch:
		if a.Epoch < b.Epoch {
			return -1
		}
		return 1
	case a.Revision != b.Revision:
		if a.Revision < b.Revision {
			return -1
		}
		return 1
	}
	return 0
}

// Decision is what the operator does with a release after Admit.
type Decision struct {
	// Status is the status the release must carry. When Persist is set, the operator writes
	// it, conditional on the resourceVersion it read, and does nothing else on this read.
	Status  loopruntimev1.EnvironmentReleaseStatus
	Persist bool
	// Effects says the revision of the intent may have effects on this read: the intent the
	// read shows is the spec's and nothing refuses it.
	Effects bool
}

// Admit decides, from one read of a release, the status to record before any effect and
// whether the revision's effects may start. It never starts effects on a read whose status
// does not already hold the spec's intent: the intent must be persisted first.
func Admit(r *loopruntimev1.EnvironmentRelease) Decision {
	st := *r.Status.DeepCopy()
	if r.DeletionTimestamp != nil {
		changed := st.Phase != loopruntimev1.ReleaseDeleting
		st.Phase = loopruntimev1.ReleaseDeleting
		changed = setCondition(&st, r.Generation, loopruntimev1.TypeReady, metav1.ConditionFalse, ReasonDeleting, "the release is being deleted") || changed
		return Decision{Status: st, Persist: changed}
	}
	want, err := IntentOf(r)
	if err != nil {
		return refuse(r, st, ReasonSnapshotInvalid, fmt.Sprintf("the spec's snapshot: %v", err))
	}
	if st.Intent != nil {
		switch c := compareKey(want, *st.Intent); {
		case c < 0:
			return refuse(r, st, ReasonRevisionRegressed, fmt.Sprintf("the spec names epoch %d revision %d, below the intent's epoch %d revision %d",
				want.Epoch, want.Revision, st.Intent.Epoch, st.Intent.Revision))
		case c == 0 && want.SnapshotDigest != st.Intent.SnapshotDigest:
			return refuse(r, st, ReasonSnapshotChanged, fmt.Sprintf("the spec names epoch %d revision %d with snapshot %s, but the intent holds snapshot %s",
				want.Epoch, want.Revision, want.SnapshotDigest, st.Intent.SnapshotDigest))
		case c == 0 && want.Generation == st.Intent.Generation:
			// The intent on record is the spec's: the revision may go on.
			return Decision{Status: st, Effects: true}
		}
	}
	// A new revision, or the same content under a new generation: a fresh intent, with no
	// observation of anything before it.
	st.Intent = &want
	st.ObservedGeneration = r.Generation
	st.ObservedRevision = want.Revision
	st.Phase = loopruntimev1.ReleaseAccepted
	st.Components = nil
	meta.RemoveStatusCondition(&st.Conditions, loopruntimev1.TypeStalled)
	setCondition(&st, r.Generation, loopruntimev1.TypeReady, metav1.ConditionFalse, ReasonRevisionAccepted,
		fmt.Sprintf("epoch %d revision %d is accepted and not certified yet", want.Epoch, want.Revision))
	setCondition(&st, r.Generation, loopruntimev1.TypeReconciling, metav1.ConditionTrue, ReasonRevisionAccepted,
		fmt.Sprintf("applying epoch %d revision %d", want.Epoch, want.Revision))
	return Decision{Status: st, Persist: true}
}

// refuse records why the spec cannot be applied and starts no effect. Ready is False: it is
// about the release's current generation, which nothing will apply, even while what the
// intent applied keeps running.
func refuse(r *loopruntimev1.EnvironmentRelease, st loopruntimev1.EnvironmentReleaseStatus, reason, message string) Decision {
	changed := setCondition(&st, r.Generation, loopruntimev1.TypeStalled, metav1.ConditionTrue, reason, message)
	changed = setCondition(&st, r.Generation, loopruntimev1.TypeReady, metav1.ConditionFalse, reason, message) || changed
	return Decision{Status: st, Persist: changed}
}

// Certify sets the Ready condition from the components observed for the intent. Ready is
// True only when the release is not being deleted, the status was computed from the
// release's current generation and revision, the intent is the spec's, every declared
// component has exactly one observation, and that observation is Ready and was made for
// the intent's epoch, revision and generation. Reconciling is the opposite of Ready: a
// certified release has nothing left to reconcile. deferred is why the objects the revision
// defers on a root it shares with the confirmed revision cannot be written
// (Applier.DeferredRefusal), or "": with it the revision is not Ready, since once the API
// activated it the cell could only stall on its confirmation. It returns whether the status
// changed.
func Certify(r *loopruntimev1.EnvironmentRelease, st *loopruntimev1.EnvironmentReleaseStatus, declared []string, deferred string) bool {
	status, reason, message := certification(r, st, declared, deferred)
	return setReady(r, st, status, reason, message)
}

// CertifyEmpty sets the Ready condition of a revision that holds no root at all: True as
// Empty on the same terms as Certify, the release not being deleted and the status the
// intent's, with no component observed. The cell does not decide that an empty revision may
// be activated: the core activates one only for the removal of the last app
// (delivery_decide), and until then the confirmed revision keeps running. It returns
// whether the status changed.
func CertifyEmpty(r *loopruntimev1.EnvironmentRelease, st *loopruntimev1.EnvironmentReleaseStatus) bool {
	status, reason, message := emptyCertification(r, st)
	return setReady(r, st, status, reason, message)
}

func emptyCertification(r *loopruntimev1.EnvironmentRelease, st *loopruntimev1.EnvironmentReleaseStatus) (metav1.ConditionStatus, string, string) {
	if status, reason, message, current := intentCurrent(r, st); !current {
		return status, reason, message
	}
	if len(st.Components) > 0 {
		return metav1.ConditionFalse, ReasonComponentsNotReady,
			fmt.Sprintf("component %s is observed but revision %d holds no root", st.Components[0].Name, st.Intent.Revision)
	}
	return metav1.ConditionTrue, ReasonEmpty, fmt.Sprintf("revision %d holds no root", st.Intent.Revision)
}

// setReady writes the Ready condition and Reconciling, its opposite.
func setReady(r *loopruntimev1.EnvironmentRelease, st *loopruntimev1.EnvironmentReleaseStatus, status metav1.ConditionStatus, reason, message string) bool {
	reconciling := metav1.ConditionTrue
	if status == metav1.ConditionTrue {
		reconciling = metav1.ConditionFalse
	}
	changed := setCondition(st, r.Generation, loopruntimev1.TypeReady, status, reason, message)
	return setCondition(st, r.Generation, loopruntimev1.TypeReconciling, reconciling, reason, message) || changed
}

// intentCurrent reports whether the status may certify anything: the release is not being
// deleted, and the status was computed from its current generation and the spec's intent.
// When it may not, it returns the Ready condition that says why.
func intentCurrent(r *loopruntimev1.EnvironmentRelease, st *loopruntimev1.EnvironmentReleaseStatus) (metav1.ConditionStatus, string, string, bool) {
	if r.DeletionTimestamp != nil || st.Phase == loopruntimev1.ReleaseDeleting {
		return metav1.ConditionFalse, ReasonDeleting, "the release is being deleted", false
	}
	if want, err := IntentOf(r); err != nil || st.ObservedGeneration != r.Generation || st.Intent == nil || *st.Intent != want ||
		st.ObservedRevision != st.Intent.Revision {
		return metav1.ConditionFalse, ReasonGenerationChanged,
			fmt.Sprintf("the status was computed from generation %d and revision %d, the release is at generation %d and revision %d",
				st.ObservedGeneration, st.ObservedRevision, r.Generation, r.Spec.Revision), false
	}
	return "", "", "", true
}

func certification(r *loopruntimev1.EnvironmentRelease, st *loopruntimev1.EnvironmentReleaseStatus, declared []string, deferred string) (metav1.ConditionStatus, string, string) {
	if status, reason, message, current := intentCurrent(r, st); !current {
		return status, reason, message
	}
	// A refused deferred write comes before the components: a component that is not Ready
	// yet can heal by itself, the refusal waits on another owner, and the status keeps
	// saying so for as long as it lasts.
	if deferred != "" {
		return metav1.ConditionFalse, ReasonDeferredWriteRefused, fmt.Sprintf("revision %d cannot be confirmed: %s", st.Intent.Revision, deferred)
	}
	if len(declared) == 0 {
		return metav1.ConditionFalse, ReasonNoComponents, "the revision declares no component"
	}
	byName := map[string][]loopruntimev1.ComponentStatus{}
	for _, c := range st.Components {
		byName[c.Name] = append(byName[c.Name], c)
	}
	seen := map[string]bool{}
	// A component is Paused only once its pause is certified (the applier's pause rule): it
	// is what the revision declares, and certifies it as Ready does.
	paused := 0
	for _, name := range declared {
		if seen[name] {
			return metav1.ConditionFalse, ReasonComponentsNotReady, fmt.Sprintf("component %s is declared twice", name)
		}
		seen[name] = true
		obs := byName[name]
		switch {
		case len(obs) != 1:
			return metav1.ConditionFalse, ReasonComponentsNotReady, fmt.Sprintf("component %s has %d observations for revision %d", name, len(obs), st.Intent.Revision)
		case obs[0].Epoch != st.Intent.Epoch || obs[0].Revision != st.Intent.Revision || obs[0].Generation != st.Intent.Generation:
			return metav1.ConditionFalse, ReasonComponentsNotReady, fmt.Sprintf("component %s was observed for epoch %d revision %d generation %d, not epoch %d revision %d generation %d",
				name, obs[0].Epoch, obs[0].Revision, obs[0].Generation, st.Intent.Epoch, st.Intent.Revision, st.Intent.Generation)
		case obs[0].State == loopruntimev1.ComponentPaused:
			paused++
		case obs[0].State != loopruntimev1.ComponentReady:
			return metav1.ConditionFalse, ReasonComponentsNotReady, fmt.Sprintf("component %s is %s: %s", name, obs[0].State, obs[0].Reason)
		}
	}
	for name := range byName {
		if !seen[name] {
			return metav1.ConditionFalse, ReasonComponentsNotReady, fmt.Sprintf("component %s is observed but not declared by revision %d", name, st.Intent.Revision)
		}
	}
	// A revision pauses the environment as a whole: the API takes every component of a paused
	// revision Paused, and of any other Ready, so a revision that leaves part of it running
	// certifies neither.
	switch {
	case paused == len(declared):
		return metav1.ConditionTrue, ReasonAllComponentsCertified, fmt.Sprintf("all %d components are paused for revision %d", len(declared), st.Intent.Revision)
	case paused > 0:
		return metav1.ConditionFalse, ReasonComponentsNotReady, fmt.Sprintf("%d of %d components are paused for revision %d, and a revision pauses all of them or none",
			paused, len(declared), st.Intent.Revision)
	}
	return metav1.ConditionTrue, ReasonAllComponentsReady, fmt.Sprintf("all %d components are ready for revision %d", len(declared), st.Intent.Revision)
}

// setCondition sets one condition, its message cut to the status bound, and reports whether
// anything changed.
func setCondition(st *loopruntimev1.EnvironmentReleaseStatus, generation int64, typ string, status metav1.ConditionStatus, reason, message string) bool {
	return meta.SetStatusCondition(&st.Conditions, metav1.Condition{
		Type: typ, Status: status, Reason: reason, Message: truncate(message, loopruntimev1.MaxStatusMessageLength),
		ObservedGeneration: generation,
	})
}

// ellipsis ends a cut message.
const ellipsis = "…"

// truncate cuts s to at most n UTF-8 bytes, the ellipsis included, on a character
// boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	end := n - len(ellipsis)
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + ellipsis
}
