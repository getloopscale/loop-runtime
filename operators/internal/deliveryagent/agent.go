// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package deliveryagent is a cell's delivery agent: it claims the cell's commands from
// the API's cell gateway, writes each revision as the environment's EnvironmentRelease,
// reads back the release from the API server and replies with what it read (AckAttempt and
// StatusVersion in formal/delivery), and reports the releases' statuses at the status
// version the API holds (Reporter). The agent writes only the release's spec, under its
// own ServiceAccount; the cell's admission policy holds it to the namespace's registration
// and refuses a lower revision, whatever the agent sends.
package deliveryagent

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// ReleaseName is the name of the one EnvironmentRelease an environment has, in its App
// namespace.
const ReleaseName = "release"

// FieldOwner is the field manager of the agent's writes.
const FieldOwner = "loop-runtime-delivery-agent"

// How long a command is given back for, by cause. Each only schedules the next claim of
// the command; none decides an outcome.
const (
	// RetryNotRegistered: the cell has no registration, App namespace or epoch for the
	// command yet; the tenant controller writes them.
	RetryNotRegistered = 30 * time.Second
	// RetryWrite: the write did not land, or the release changed under it.
	RetryWrite = 10 * time.Second
	// RetryRefused: the API server refused the write; the parameter of the namespace may
	// not have caught up with the registration yet.
	RetryRefused = time.Minute
	// RetryUnsupported: a kind of command this agent does not carry.
	RetryUnsupported = cellapi.MaxRetryAfter
	// RetryTombstone: a deletion's retire whose epoch the registration's tombstone does not
	// cover yet; core writes it.
	RetryTombstone = 30 * time.Second
)

// operationDelete is the operation kind of the deletion's retire. The only retire this agent
// takes: a move's is given back as a command it does not carry.
const operationDelete = "delete"

// Gateway is what the agent asks of the API's cell gateway; *cellapi.Client is one.
type Gateway interface {
	Claim(ctx context.Context, batch int32) ([]cellapi.Command, error)
	Acknowledge(ctx context.Context, commandID string, ack cellapi.Acknowledgement) error
	Defer(ctx context.Context, commandID string, d cellapi.Deferral) error
	Fail(ctx context.Context, commandID string, f cellapi.Failure) error
	// StatusVersions also answers the outcome of each candidate named: the agent asks it
	// for the revision a newer command replaces.
	StatusVersions(ctx context.Context, environmentUIDs []string, candidates []cellapi.CandidateRef) ([]int64, []cellapi.CandidateOutcome, error)
	Retired(ctx context.Context, commandID string, r cellapi.Retirement) error
}

// Config is what the agent needs.
type Config struct {
	// CellID is the cell the agent runs in; it reads only registrations for it.
	CellID string
	// PlatformNamespace holds the cell's EnvironmentRegistrations.
	PlatformNamespace string
	Gateway           Gateway
	// Reader reads straight from the API server, never from an informer cache: a
	// read-back must see the write, and a registration must be the current one.
	Reader client.Reader
	// Writer applies the release's spec.
	Writer client.Writer
	// StatusWriter records on the release's status the outcome of its revision
	// (status.candidateOutcome), the one status field the agent writes.
	StatusWriter client.SubResourceWriter
	// Retirer ends an environment in the cell for a retire command. Nil until the cell's write
	// barrier serves the deletion: a retire is then given back as a command the agent does not
	// carry.
	Retirer Retirer
	// Batch is how many commands one claim asks for.
	Batch int32
	// PollInterval is the pause after a claim that brought fewer than Batch commands.
	PollInterval time.Duration
	// MaxBackoff bounds the pause after a claim that failed.
	MaxBackoff time.Duration
	// ReplyAttempts is how many times one reply is sent while its outcome is unknown.
	ReplyAttempts int
	// Sleep waits d or until ctx ends; nil waits on a timer.
	Sleep func(ctx context.Context, d time.Duration) error
	Log   logr.Logger
}

func (c Config) validate() error {
	switch {
	case c.CellID == "" || c.PlatformNamespace == "":
		return errors.New("delivery agent: no cell ID or platform namespace")
	case c.Gateway == nil || c.Reader == nil || c.Writer == nil || c.StatusWriter == nil:
		return errors.New("delivery agent: no gateway, reader, writer or status writer")
	case c.Batch < 1:
		return fmt.Errorf("delivery agent: batch %d is below 1", c.Batch)
	case c.PollInterval <= 0 || c.MaxBackoff < c.PollInterval:
		return fmt.Errorf("delivery agent: poll interval %s and max backoff %s", c.PollInterval, c.MaxBackoff)
	case c.ReplyAttempts < 1:
		return fmt.Errorf("delivery agent: reply attempts %d is below 1", c.ReplyAttempts)
	}
	return nil
}

// Agent is a cell's delivery agent.
type Agent struct {
	cfg Config
}

// New checks the configuration and returns the agent.
func New(cfg Config) (*Agent, error) {
	if cfg.Sleep == nil {
		cfg.Sleep = sleep
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &Agent{cfg: cfg}, nil
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// NeedLeaderElection is true: one agent of the cell claims at a time. An agent that lost
// the lease and still writes is held back by the admission policy (no lower revision)
// and by the outbox (its claim is no longer current).
func (a *Agent) NeedLeaderElection() bool { return true }

// Start claims and delivers until ctx ends.
func (a *Agent) Start(ctx context.Context) error {
	backoff := a.cfg.PollInterval
	for {
		n, err := a.Round(ctx)
		wait := a.cfg.PollInterval
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			a.cfg.Log.Error(err, "delivery round failed", "retry_in", backoff)
			wait, backoff = backoff, min(2*backoff, a.cfg.MaxBackoff)
		default:
			backoff = a.cfg.PollInterval
			if n == int(a.cfg.Batch) {
				wait = 0
			}
		}
		if err := a.cfg.Sleep(ctx, wait); err != nil {
			return nil
		}
	}
}

// ErrNotServed is returned when the gateway does not serve the cell: its certificate is
// refused or the cell is not admitted. The round stops; no command is replied to.
var ErrNotServed = errors.New("the cell gateway does not serve this cell")

// Round claims once and replies to every command claimed. It returns how many commands
// it claimed, and an error when the claim failed or the gateway stopped serving the cell.
func (a *Agent) Round(ctx context.Context) (int, error) {
	cmds, err := a.cfg.Gateway.Claim(ctx, a.cfg.Batch)
	if err != nil {
		return 0, notServed(fmt.Errorf("claim: %w", err))
	}
	for _, cmd := range cmds {
		if err := a.reply(ctx, cmd, a.deliver(ctx, cmd)); err != nil {
			return len(cmds), err
		}
	}
	return len(cmds), nil
}

func notServed(err error) error {
	switch cellapi.CodeOf(err) {
	case cellapi.CodeUnauthenticated, cellapi.CodeForbidden:
		return fmt.Errorf("%w: %w", ErrNotServed, err)
	}
	return err
}

// outcome is the reply to one command: an acknowledgement, a deferral or a failure.
type outcome struct {
	ack *cellapi.Acknowledgement
	// retired confirms a retire command.
	retired    bool
	fail       bool
	retryAfter time.Duration
	reason     string
}

func giveBack(after time.Duration, format string, args ...any) outcome {
	return outcome{retryAfter: after, reason: truncate(fmt.Sprintf(format, args...))}
}

func failWith(format string, args ...any) outcome {
	return outcome{fail: true, reason: truncate(fmt.Sprintf(format, args...))}
}

func truncate(reason string) string {
	if len(reason) > cellapi.MaxReasonBytes {
		return reason[:cellapi.MaxReasonBytes]
	}
	return reason
}

// key is the order of a release's specs: (epoch, revision), lexicographic.
type key struct{ epoch, revision int64 }

func (k key) newerThan(o key) bool {
	return k.epoch > o.epoch || (k.epoch == o.epoch && k.revision > o.revision)
}

func (k key) String() string { return fmt.Sprintf("epoch %d revision %d", k.epoch, k.revision) }

// deliver is AckAttempt's Write and Read for one command (StatusVersion Write and
// ReadBack): the read-back is taken after the claim, so what the reply acknowledges was
// live after the claim began.
func (a *Agent) deliver(ctx context.Context, cmd cellapi.Command) outcome {
	if cmd.Kind == cellapi.CommandRetire && cmd.OperationKind == operationDelete && a.cfg.Retirer != nil {
		return a.retire(ctx, cmd)
	}
	if cmd.Kind != cellapi.CommandApply {
		return giveBack(RetryUnsupported, "this agent carries apply commands only, not %q", cmd.Kind)
	}
	// The digest is the canonical bytes', in any encoding: hashed as they decode.
	switch got, err := cellapi.SnapshotDigest(cmd.SnapshotEncoding, cmd.Snapshot); {
	case err != nil:
		return failWith("the snapshot does not decode: %v", err)
	case got != cmd.SnapshotDigest:
		return failWith("the snapshot does not match its digest %s", cmd.SnapshotDigest)
	case cellapi.StoredSnapshotEncoding(cmd.Snapshot) != cmd.SnapshotEncoding:
		// The release holds the bytes with no field for their encoding, and its readers
		// take it from the bytes: bytes that would read in another encoding are refused.
		return failWith("the snapshot's bytes read as encoding %q, the command names %q",
			cellapi.StoredSnapshotEncoding(cmd.Snapshot), cmd.SnapshotEncoding)
	}
	if why := aboveOperatorLevel(cmd); why != nil {
		return *why
	}
	if cmd.RestoreGeneration < 1 {
		// The gateway serves this protocol only with the generation set; a command without
		// it would write a release the restore fence cannot order.
		return failWith("the command carries restore generation %d, below 1", cmd.RestoreGeneration)
	}
	target, why := a.target(ctx, cmd)
	if why != nil {
		return *why
	}
	want := key{cmd.PlacementEpoch, cmd.Revision}
	current, err := a.read(ctx, target.namespace)
	if err != nil {
		return giveBack(RetryWrite, "read the release before writing: %v", err)
	}
	// Admit in DeliveryProtocol: only a newer key is written. An equal key is the write
	// landed before, or the command again after a lost reply; a newer key in the cell
	// fails the command. Either way the read-back decides. An equal key at a lower restore
	// generation is the command sent again by a restored API database: the write raises
	// only the generation, which the cell's admission policy admits under the same revision.
	if current != nil && want.newerThan(keyOf(current)) && current.Spec.Identity == target.identity && admitted(current) && !recorded(current) {
		// The operator's candidate may be the admitted revision this command replaces: its
		// outcome goes on the release first, or that candidate would hold the record for good.
		if current, why = a.recordReplaced(ctx, cmd, target, current); why != nil {
			return *why
		}
	}
	if current == nil || want.newerThan(keyOf(current)) ||
		(want == keyOf(current) && cmd.RestoreGeneration > generationOf(current)) {
		if why := a.write(ctx, cmd, target, current); why != nil {
			return *why
		}
	}
	return a.readBack(ctx, target, want, cmd.RestoreGeneration)
}

// recordReplaced records on the release the outcome of the revision its spec names, which
// the operator admitted and the command replaces, and returns the release read again. The
// API starts an operation of an environment only once the one before ended, so that
// outcome is terminal by the time a newer command comes; until the gateway says so, the
// command is given back.
func (a *Agent) recordReplaced(ctx context.Context, cmd cellapi.Command, t target, current *loopruntimev1.EnvironmentRelease) (*loopruntimev1.EnvironmentRelease, *outcome) {
	replaced := keyOf(current)
	_, outcomes, err := a.cfg.Gateway.StatusVersions(ctx, []string{cmd.EnvironmentUID}, []cellapi.CandidateRef{candidateOf(current)})
	if err != nil {
		o := giveBack(RetryWrite, "ask the outcome of the replaced %s: %v", replaced, err)
		return nil, &o
	}
	value, terminal := terminalOutcome(outcomes[0].Outcome)
	if !terminal {
		o := giveBack(RetryWrite, "the replaced %s is %s, not ended", replaced, outcomes[0].Outcome)
		return nil, &o
	}
	if err := recordOutcome(ctx, a.cfg.StatusWriter, current, value); err != nil {
		o := giveBack(RetryWrite, "%v", err)
		return nil, &o
	}
	again, err := a.read(ctx, t.namespace)
	switch {
	case err != nil || again == nil:
		o := giveBack(RetryWrite, "read the release after recording the outcome of %s: %v", replaced, err)
		return nil, &o
	case keyOf(again) != replaced || !recorded(again):
		// Another write moved the release in between: the next claim decides on it.
		o := giveBack(RetryWrite, "the release holds %s after recording the outcome of %s", keyOf(again), replaced)
		return nil, &o
	}
	return again, nil
}

// aboveOperatorLevel fails a command whose snapshot requires an operator level above this
// operator's (formal/delivery/OperatorUpgrade.tla, CheckRequired): a snapshot with a canary,
// which this operator does not run. The cell would otherwise take the canary unit and leave
// the component's health Unknown for good. Bytes that are no snapshot are not judged here:
// the release operator refuses them with the reason the parse gives. The reason is text the
// outbox keeps for the command; a typed code beside it is #1893.
func aboveOperatorLevel(cmd cellapi.Command) *outcome {
	canonical, err := cellapi.DecodeSnapshot(cmd.SnapshotEncoding, cmd.Snapshot)
	if err != nil {
		return nil
	}
	required, err := celldelivery.RequiredOperatorLevel(canonical)
	if err != nil || required <= celldelivery.OperatorLevel {
		return nil
	}
	o := failWith("the snapshot requires operator level %d, which runs a canary, and this cell's operator runs level %d",
		required, celldelivery.OperatorLevel)
	return &o
}

// target is where the command's release goes: the environment's App namespace and its
// identity, from the cell's registration.
type target struct {
	namespace string
	identity  loopruntimev1.EnvironmentIdentity
	// namespaces are every namespace the registration authorizes.
	namespaces []loopruntimev1.AuthorizedNamespace
	// restoreGeneration is the registration's restore generation.
	restoreGeneration int64
	// tombstone is the registration's, nil when it has none.
	tombstone *loopruntimev1.EnvironmentTombstone
}

func (a *Agent) target(ctx context.Context, cmd cellapi.Command) (target, *outcome) {
	var regs loopruntimev1.EnvironmentRegistrationList
	if err := a.cfg.Reader.List(ctx, &regs, client.InNamespace(a.cfg.PlatformNamespace)); err != nil {
		o := giveBack(RetryWrite, "list the cell's registrations: %v", err)
		return target{}, &o
	}
	// The environment UID binds the command to its registration: the API generates it and
	// it is unique across tenants. The command's tenant is the API's tenant ID, which the
	// registration does not carry (it names the tenant by UUID), so it is not compared.
	var found []loopruntimev1.EnvironmentRegistration
	for _, r := range regs.Items {
		if r.Spec.Identity.EnvironmentUID == cmd.EnvironmentUID && r.Spec.CellID == a.cfg.CellID {
			found = append(found, r)
		}
	}
	switch len(found) {
	case 0:
		o := giveBack(RetryNotRegistered, "environment %s is not registered in cell %s", cmd.EnvironmentUID, a.cfg.CellID)
		return target{}, &o
	case 1:
	default:
		o := giveBack(RetryNotRegistered, "environment %s has %d registrations in cell %s", cmd.EnvironmentUID, len(found), a.cfg.CellID)
		return target{}, &o
	}
	reg := found[0]
	switch {
	// A retire of a deleted epoch is the deletion claimed again: the retirer says whether it
	// ended (retire.go).
	case reg.Spec.Tombstone != nil && reg.Spec.Tombstone.DeletedUpToEpoch >= cmd.PlacementEpoch && cmd.Kind != cellapi.CommandRetire:
		o := failWith("environment %s is deleted in the cell up to epoch %d", cmd.EnvironmentUID, reg.Spec.Tombstone.DeletedUpToEpoch)
		return target{}, &o
	case cmd.PlacementEpoch < reg.Spec.Epoch:
		o := failWith("the command is for epoch %d and the cell authorizes epoch %d", cmd.PlacementEpoch, reg.Spec.Epoch)
		return target{}, &o
	// A retire above the registration's epoch is for a cell the environment moved out of: the
	// tenant controller registers only the cell that serves, so this one keeps the epoch it
	// served in, and the move's retire and the deletion's carry the newer one (CheckRetireAhead
	// in DeliveryProtocol). Refused, the deletion would wait for this cell for ever.
	case cmd.PlacementEpoch > reg.Spec.Epoch && cmd.Kind != cellapi.CommandRetire:
		o := giveBack(RetryNotRegistered, "the command is for epoch %d and the cell authorizes epoch %d so far", cmd.PlacementEpoch, reg.Spec.Epoch)
		return target{}, &o
	}
	var app []string
	for _, ns := range reg.Spec.Namespaces {
		if ns.Role == loopruntimev1.NamespaceRoleApp {
			app = append(app, ns.Name)
		}
	}
	if len(app) != 1 {
		o := giveBack(RetryNotRegistered, "the registration of environment %s has %d App namespaces", cmd.EnvironmentUID, len(app))
		return target{}, &o
	}
	return target{namespace: app[0], identity: reg.Spec.Identity, namespaces: reg.Spec.Namespaces,
		restoreGeneration: loopruntimev1.RestoreGenerationOf(reg.Spec.RestoreGeneration), tombstone: reg.Spec.Tombstone}, nil
}

// read returns the release in ns, or nil when there is none.
func (a *Agent) read(ctx context.Context, ns string) (*loopruntimev1.EnvironmentRelease, error) {
	return readRelease(ctx, a.cfg.Reader, ns)
}

// readRelease returns the release in ns as reader holds it, or nil when there is none.
func readRelease(ctx context.Context, reader client.Reader, ns string) (*loopruntimev1.EnvironmentRelease, error) {
	var r loopruntimev1.EnvironmentRelease
	err := reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: ReleaseName}, &r)
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	}
	return &r, nil
}

func keyOf(r *loopruntimev1.EnvironmentRelease) key { return key{r.Spec.Epoch, r.Spec.Revision} }

func generationOf(r *loopruntimev1.EnvironmentRelease) int64 {
	return loopruntimev1.RestoreGenerationOf(r.Spec.RestoreGeneration)
}

// write applies the command's spec. With a current release, the apply is conditional on
// the resourceVersion read, so a release changed since is read again on the next claim.
// It returns an outcome only when the write's refusal settles the command; any other
// failure leaves the outcome to the read-back, because a write whose answer was lost may
// still have landed.
func (a *Agent) write(ctx context.Context, cmd cellapi.Command, t target, current *loopruntimev1.EnvironmentRelease) *outcome {
	var err error
	if current == nil {
		// Absent when read: create it, so a release another writer created since is
		// refused (AlreadyExists) rather than written over unread. A server-side apply
		// with no resourceVersion would create or update, whichever it finds.
		err = a.cfg.Writer.Create(ctx, &loopruntimev1.EnvironmentRelease{
			ObjectMeta: metav1.ObjectMeta{Name: ReleaseName, Namespace: t.namespace},
			Spec: loopruntimev1.EnvironmentReleaseSpec{
				Identity: t.identity, Epoch: cmd.PlacementEpoch, Revision: cmd.Revision, Snapshot: cmd.Snapshot,
				RestoreGeneration: cmd.RestoreGeneration,
			},
		}, client.FieldOwner(FieldOwner))
	} else {
		// Present when read: apply the spec over that version only.
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": loopruntimev1.GroupVersion.String(),
			"kind":       "EnvironmentRelease",
			"metadata":   map[string]any{"name": ReleaseName, "namespace": t.namespace, "resourceVersion": current.ResourceVersion},
			"spec": map[string]any{
				"identity": map[string]any{
					"tenantID": t.identity.TenantID, "projectID": t.identity.ProjectID, "environmentUID": t.identity.EnvironmentUID,
				},
				"epoch":    cmd.PlacementEpoch,
				"revision": cmd.Revision,
				"snapshot": base64.StdEncoding.EncodeToString(cmd.Snapshot),
				// Under the agent's field manager, an apply without the field would remove
				// it; the admission policy then refuses the write as a lower generation.
				"restoreGeneration": cmd.RestoreGeneration,
			},
		}}
		err = a.cfg.Writer.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(FieldOwner), client.ForceOwnership)
	}
	switch {
	case err == nil:
		return nil
	case deniedByPolicy(err):
		o := giveBack(RetryRefused, "the API server forbids the release: %v", err)
		return &o
	case apierrors.IsInvalid(err), apierrors.IsRequestEntityTooLargeError(err), apierrors.IsBadRequest(err):
		o := failWith("the API server refuses the release: %v", err)
		return &o
	case apierrors.IsConflict(err), apierrors.IsNotFound(err), apierrors.IsAlreadyExists(err):
		o := giveBack(RetryWrite, "the release changed while it was written: %v", err)
		return &o
	}
	a.cfg.Log.Info("write of the release has no answer; the read-back decides", "namespace", t.namespace, "error", err.Error())
	return nil
}

// deniedByPolicy is true for a refusal by the cell's admission policy. Its decision
// follows the namespace's parameter, which the tenant controller writes from the
// registration and may not have caught up with yet, so the command is given back. The API
// server answers 403 for a failed validation, and 422 Invalid when the parameter is
// missing. Only that 422 is given back: the policy also answers 422 for a release spec
// changed under the same revision, a refusal of the content that no retry fixes. The
// message is the API server's (k8s.io/apiserver policy dispatcher, Kubernetes 1.34), and
// TestAgentGivesBackAWriteRefusedForAMissingParameter holds it on the envtest version.
func deniedByPolicy(err error) bool {
	return apierrors.IsForbidden(err) || (apierrors.IsInvalid(err) && strings.Contains(err.Error(), missingParameter))
}

// missingParameter is how the API server says that a binding with parameterNotFoundAction
// Deny found no parameter.
const missingParameter = "no params found for policy binding"

// readBack is AckAttempt's Read: the release as the API server holds it now.
func (a *Agent) readBack(ctx context.Context, t target, want key, generation int64) outcome {
	r, err := a.read(ctx, t.namespace)
	switch {
	case err != nil:
		return giveBack(RetryWrite, "read the release back: %v", err)
	case r == nil:
		return giveBack(RetryWrite, "the release is not there after the write")
	case r.Spec.Identity != t.identity:
		return foreignRelease(r, t)
	case keyOf(r).newerThan(want):
		return failWith("the cell holds %s, above the command's %s", keyOf(r), want)
	case want.newerThan(keyOf(r)):
		return giveBack(RetryWrite, "the cell holds %s after the write, below the command's %s", keyOf(r), want)
	case generationOf(r) > generation:
		// A restore of the API database fenced the release past the database that sent
		// this command: the command is from before the restore.
		return failWith("the cell holds restore generation %d, above the command's %d", generationOf(r), generation)
	case generationOf(r) < generation:
		return giveBack(RetryWrite, "the cell holds restore generation %d after the write, below the command's %d", generationOf(r), generation)
	}
	held, err := releaseDigest(r)
	if err != nil {
		return failWith("the release the cell holds does not decode: %v", err)
	}
	return outcome{ack: &cellapi.Acknowledgement{ResourceUID: string(r.UID), Generation: r.Generation, SnapshotDigest: held}}
}

// foreignRelease gives the command back when the release read back names another
// environment than the registration read before it: the namespace changed hands in
// between, and what the agent read is not this environment's to acknowledge.
func foreignRelease(r *loopruntimev1.EnvironmentRelease, t target) outcome {
	return giveBack(RetryWrite, "the release in namespace %s is environment %s's, not %s's",
		t.namespace, r.Spec.Identity.EnvironmentUID, t.identity.EnvironmentUID)
}

// releaseDigest is the digest of the release's snapshot: the hex SHA-256 of its canonical
// bytes, in the encoding its bytes name.
func releaseDigest(r *loopruntimev1.EnvironmentRelease) (string, error) {
	return cellapi.StoredSnapshotDigest(r.Spec.Snapshot)
}

// reply sends the outcome under the command's claim, again while its outcome is unknown,
// up to ReplyAttempts times. A refusal ends the reply; only a refusal of the cell itself
// ends the round.
func (a *Agent) reply(ctx context.Context, cmd cellapi.Command, o outcome) error {
	log := a.cfg.Log.WithValues("command", cmd.ID, "environment", cmd.EnvironmentUID, "epoch", cmd.PlacementEpoch, "revision", cmd.Revision)
	send := func() error {
		switch {
		case o.ack != nil:
			ack := *o.ack
			ack.ClaimID = cmd.ClaimID
			return a.cfg.Gateway.Acknowledge(ctx, cmd.ID, ack)
		case o.retired:
			return a.cfg.Gateway.Retired(ctx, cmd.ID, cellapi.Retirement{ClaimID: cmd.ClaimID})
		case o.fail:
			return a.cfg.Gateway.Fail(ctx, cmd.ID, cellapi.Failure{ClaimID: cmd.ClaimID, Reason: o.reason})
		}
		return a.cfg.Gateway.Defer(ctx, cmd.ID, cellapi.Deferral{
			ClaimID: cmd.ClaimID, RetryAfterSeconds: int64(o.retryAfter / time.Second), Reason: o.reason,
		})
	}
	var err error
	for attempt := 1; attempt <= a.cfg.ReplyAttempts; attempt++ {
		if err = send(); !errors.Is(err, cellapi.ErrUnavailable) {
			break
		}
		if attempt < a.cfg.ReplyAttempts {
			if serr := a.cfg.Sleep(ctx, time.Duration(attempt)*time.Second); serr != nil {
				return serr
			}
		}
	}
	switch code := cellapi.CodeOf(err); {
	case err == nil:
		log.Info("replied", "acknowledged", o.ack != nil, "retired", o.retired, "failed", o.fail, "reason", o.reason)
		return nil
	case code == cellapi.CodeUnauthenticated || code == cellapi.CodeForbidden:
		return notServed(err)
	case code == cellapi.CodeClaimNotCurrent:
		// The claim expired or was replaced: the command comes back in a later claim if
		// it is still due.
		log.Info("the claim is no longer current", "detail", err.Error())
	case code != "":
		log.Error(err, "the outbox refused the reply", "code", code)
	default:
		// Still unknown after every attempt: the claim expires and the command is
		// claimed again.
		log.Error(err, "the reply's outcome is unknown")
	}
	return nil
}
