// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

// The reads of the cell operator deploy journey (journey_cell_operator_deploy_live_test.go):
// what the API recorded of a deploy delivered through the outbox, what the cell that delivers
// by operator holds of it, what must be absent (Argo CD, Gitea, git), and the recording proxy
// the journey puts in front of the API to repeat the CLI's own request. Nothing here is tied to
// Ginkgo, so cell_operator_deploy_test.go covers it without staging.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

const (
	// platformDBSecret holds the platform database's addresses on core; worker-uri is the
	// background role's, which may read the delivery tables and the platform events of every
	// tenant (the *_worker_cross_tenant policies of api/internal/db/schema.gen.sql).
	platformDBSecret    = "loop-runtime-db-credentials"
	platformDBWorkerKey = "worker-uri"

	// deliveryNamespaceLabel marks a namespace the tenant controller created for an
	// environment of a cell that delivers by operator, and environmentUIDLabel names that
	// environment (operators/internal/environment, environment_delivery.go).
	deliveryNamespaceLabel = "runtime.getloopscale.com/delivery-namespace"
	environmentUIDLabel    = "runtime.getloopscale.com/environment"

	// leaderGenerationConfigMap holds the cell operator's leader generation, and
	// barrierRecordPrefix names each environment's barrier record, both in the cell's platform
	// namespace (operators/internal/barrier, generation.go and record.go).
	leaderGenerationConfigMap = "loop-runtime-leader-generation"
	barrierRecordPrefix       = "barrier-"

	// tenantRegistryTokenSecret is the token the registry token minter keeps in each tenant
	// namespace, which the policy-controller reads image signatures with
	// (charts/loop-runtime-admission-policies, tenantImagePolicy.registryToken).
	tenantRegistryTokenSecret = "tenant-registry-token"

	// appNameLabel is the label of an app's workloads and pods that names the app, in every
	// snapshot the API renders (api/internal/manifests/testdata/cell-snapshot).
	appNameLabel = "runtime.getloopscale.com/app-name"

	// operatorDeployVersionFile is the file the probe app answers on GET /version
	// (fixtures/env-probe/server.js): the journey writes the round's marker in it.
	operatorDeployVersionFile = "version.txt"
)

// DeliveryReader reads the delivery outbox and the platform events, as the platform's
// background role, in read-only transactions.
type DeliveryReader struct {
	conn *pgx.Conn
}

// OpenDeliveryReader connects to the platform database with the worker address of the Secret
// platformDBSecret on core. Every transaction of the connection is read-only
// (default_transaction_read_only), so the journey cannot change what it checks. No error
// carries the address, which holds a password.
func OpenDeliveryReader(ctx context.Context, kubectl Kubectl, core string) (*DeliveryReader, error) {
	out, err := kubectl(ctx, "--context", core, "-n", platformNamespace, "get", "secret", platformDBSecret,
		"-o", "jsonpath={.data."+platformDBWorkerKey+"}")
	if err != nil {
		return nil, fmt.Errorf("read the Secret %s/%s on %s: %w", platformNamespace, platformDBSecret, core, err)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out))
	if err != nil || len(raw) == 0 {
		return nil, fmt.Errorf("the Secret %s/%s on %s has no base64 %s", platformNamespace, platformDBSecret, core, platformDBWorkerKey)
	}
	config, err := ReadOnlyConnConfig(string(raw))
	if err != nil {
		return nil, err
	}
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("connect to the platform database as the worker role: %s", redactPostgresError(err))
	}
	return &DeliveryReader{conn: conn}, nil
}

// ReadOnlyConnConfig parses a database address into a connection whose transactions are all
// read-only. The error never repeats the address.
func ReadOnlyConnConfig(address string) (*pgx.ConnConfig, error) {
	config, err := pgx.ParseConfig(address)
	if err != nil {
		return nil, errors.New("the platform database address does not parse")
	}
	config.RuntimeParams["default_transaction_read_only"] = "on"
	config.RuntimeParams["application_name"] = "dogfood-cell-operator-deploy"
	if config.ConnectTimeout == 0 {
		config.ConnectTimeout = 10 * time.Second
	}
	return config, nil
}

// redactPostgresError drops what follows "password=" in a driver error, should one carry it.
func redactPostgresError(err error) string {
	return regexp.MustCompile(`password=\S+`).ReplaceAllString(err.Error(), "password=<redacted>")
}

// Close closes the connection.
func (r *DeliveryReader) Close(ctx context.Context) error { return r.conn.Close(ctx) }

// LiveDeliveryEnvironments counts the environments registered for delivery on cell that are
// not deleted.
func (r *DeliveryReader) LiveDeliveryEnvironments(ctx context.Context, cell string) (int, error) {
	var n int
	err := r.conn.QueryRow(ctx, `SELECT count(*) FROM delivery_environments WHERE cell_id = $1 AND deleted_at IS NULL`, cell).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count the live delivery environments of %s: %s", cell, redactPostgresError(err))
	}
	return n, nil
}

// LiveEnvironmentUID returns the UUID of the one environment of tenantID's project that the
// outbox holds live under that name. A deleted one keeps its row, so a journey reads the UUID
// before it deletes the environment and the State of that UUID after.
func (r *DeliveryReader) LiveEnvironmentUID(ctx context.Context, tenantID, project, environment string) (string, error) {
	rows, err := r.conn.Query(ctx, `SELECT environment_uid::text FROM delivery_environments
		WHERE tenant_id = $1 AND project_id = $2 AND environment = $3 AND deleted_at IS NULL`, tenantID, project, environment)
	if err != nil {
		return "", fmt.Errorf("read the delivery environment %s/%s of %s: %s", project, environment, tenantID, redactPostgresError(err))
	}
	uids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", fmt.Errorf("read the delivery environment %s/%s of %s: %s", project, environment, tenantID, redactPostgresError(err))
	}
	if len(uids) != 1 {
		return "", fmt.Errorf("the outbox holds %d live delivery environments %s/%s of %s, want 1: %v", len(uids), project, environment, tenantID, uids)
	}
	return uids[0], nil
}

// DeliveryEnvironment is a row of delivery_environments.
type DeliveryEnvironment struct {
	UID            string
	TenantID       string
	ProjectID      string
	Environment    string
	CellID         string
	PlacementEpoch int64
	LastRevision   int64
	ActiveRevision *int64
	Deleted        bool
}

// DeliveryOperation is a row of delivery_operations.
type DeliveryOperation struct {
	ID               string
	Kind             string
	State            string
	Revision         int64
	ReleaseID        string
	TerminalEventKey string
}

// DeliveryCommand is a row of delivery_commands.
type DeliveryCommand struct {
	ID             string
	CellID         string
	Kind           string
	State          string
	Revision       int64
	PlacementEpoch int64
}

// DeliveryEvent is a platform event the delivery wrote for an environment (its key starts
// with delivery/<environment UUID>/).
type DeliveryEvent struct {
	Key  string
	Type string
}

// DeliveryState is what the outbox holds of one environment.
type DeliveryState struct {
	Environment *DeliveryEnvironment
	Revisions   []int64
	Operations  []DeliveryOperation
	Commands    []DeliveryCommand
	Events      []DeliveryEvent
}

// State reads, in one read-only repeatable read transaction, what the outbox holds of the
// environment environmentUID.
func (r *DeliveryReader) State(ctx context.Context, environmentUID string) (DeliveryState, error) {
	var state DeliveryState
	tx, err := r.conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return state, fmt.Errorf("begin a read of the outbox: %s", redactPostgresError(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var e DeliveryEnvironment
	err = tx.QueryRow(ctx, `SELECT environment_uid::text, tenant_id, project_id, environment, cell_id, placement_epoch,
			last_revision, active_revision, deleted_at IS NOT NULL
		FROM delivery_environments WHERE environment_uid = $1::uuid`, environmentUID).
		Scan(&e.UID, &e.TenantID, &e.ProjectID, &e.Environment, &e.CellID, &e.PlacementEpoch, &e.LastRevision, &e.ActiveRevision, &e.Deleted)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return state, nil
	case err != nil:
		return state, fmt.Errorf("read the delivery environment %s: %s", environmentUID, redactPostgresError(err))
	}
	state.Environment = &e

	if err := collect(ctx, tx, `SELECT revision FROM delivery_revisions WHERE environment_uid = $1::uuid ORDER BY revision`,
		environmentUID, func(rows pgx.Rows) error {
			var revision int64
			err := rows.Scan(&revision)
			state.Revisions = append(state.Revisions, revision)
			return err
		}); err != nil {
		return state, fmt.Errorf("read the revisions of %s: %w", environmentUID, err)
	}
	if err := collect(ctx, tx, `SELECT operation_id::text, operation_kind, state, revision, release_id, COALESCE(terminal_event_key, '')
		FROM delivery_operations WHERE environment_uid = $1::uuid ORDER BY created_at, operation_id`,
		environmentUID, func(rows pgx.Rows) error {
			var o DeliveryOperation
			err := rows.Scan(&o.ID, &o.Kind, &o.State, &o.Revision, &o.ReleaseID, &o.TerminalEventKey)
			state.Operations = append(state.Operations, o)
			return err
		}); err != nil {
		return state, fmt.Errorf("read the operations of %s: %w", environmentUID, err)
	}
	if err := collect(ctx, tx, `SELECT id::text, cell_id, kind, state, revision, placement_epoch
		FROM delivery_commands WHERE environment_uid = $1::uuid ORDER BY created_at, id`,
		environmentUID, func(rows pgx.Rows) error {
			var c DeliveryCommand
			err := rows.Scan(&c.ID, &c.CellID, &c.Kind, &c.State, &c.Revision, &c.PlacementEpoch)
			state.Commands = append(state.Commands, c)
			return err
		}); err != nil {
		return state, fmt.Errorf("read the commands of %s: %w", environmentUID, err)
	}
	// The key is the one delivery_record_operation_end writes: delivery/<environment>/<operation>/<transition>.
	if err := collect(ctx, tx, `SELECT idempotency_key, event_type FROM platform_events
		WHERE tenant_id = $2 AND idempotency_key LIKE 'delivery/' || $1 || '/%' ORDER BY id`,
		environmentUID, func(rows pgx.Rows) error {
			var ev DeliveryEvent
			err := rows.Scan(&ev.Key, &ev.Type)
			state.Events = append(state.Events, ev)
			return err
		}, e.TenantID); err != nil {
		return state, fmt.Errorf("read the delivery events of %s: %w", environmentUID, err)
	}
	return state, nil
}

func collect(ctx context.Context, tx pgx.Tx, sql, environmentUID string, scan func(pgx.Rows) error, more ...any) error {
	rows, err := tx.Query(ctx, sql, append([]any{environmentUID}, more...)...)
	if err != nil {
		return errors.New(redactPostgresError(err))
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return errors.New(redactPostgresError(err))
		}
	}
	if err := rows.Err(); err != nil {
		return errors.New(redactPostgresError(err))
	}
	return nil
}

// DeliveryEventKey is the key of the terminal event of an operation's transition.
func DeliveryEventKey(environmentUID, operationID, transition string) string {
	return "delivery/" + environmentUID + "/" + operationID + "/" + transition
}

// DeliveredFirstRevision reports, as one error that names each problem, how state differs
// from an environment of cell whose first deploy, of release releaseID, was delivered through
// the outbox and decided: revision 1 alone, one deploy operation that succeeded with that
// release, one deploy.succeeded event under the operation's key, and one apply command the
// cell acknowledged at revision 1 and the environment's placement epoch.
func DeliveredFirstRevision(state DeliveryState, cell, releaseID string) error {
	env := state.Environment
	if env == nil {
		return errors.New("the environment is not registered for delivery")
	}
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if env.Deleted {
		add("the delivery environment is deleted")
	}
	if env.CellID != cell {
		add("the delivery environment is on %s, not %s", env.CellID, cell)
	}
	if env.LastRevision != 1 {
		add("last_revision is %d, want 1", env.LastRevision)
	}
	if env.ActiveRevision == nil || *env.ActiveRevision != 1 {
		add("active_revision is %s, want 1", int64Text(env.ActiveRevision))
	}
	if !slices.Equal(state.Revisions, []int64{1}) {
		add("the revisions are %v, want [1]", state.Revisions)
	}
	var operationID string
	if len(state.Operations) != 1 {
		add("%d operations, want one deploy: %+v", len(state.Operations), state.Operations)
	} else {
		op := state.Operations[0]
		operationID = op.ID
		if op.Kind != "deploy" || op.State != "succeeded" || op.Revision != 1 {
			add("the operation is %s %s at revision %d, want a deploy that succeeded at revision 1", op.Kind, op.State, op.Revision)
		}
		if op.ReleaseID != releaseID {
			add("the operation delivered release %s, not the active release %s", op.ReleaseID, releaseID)
		}
		if want := DeliveryEventKey(env.UID, op.ID, "succeeded"); op.TerminalEventKey != want {
			add("the operation's terminal event key is %q, want %q", op.TerminalEventKey, want)
		}
	}
	var succeeded []DeliveryEvent
	for _, ev := range state.Events {
		if ev.Type == "deploy.succeeded" {
			succeeded = append(succeeded, ev)
		}
	}
	switch {
	case len(succeeded) != 1:
		add("%d deploy.succeeded events, want exactly one: %+v", len(succeeded), state.Events)
	case operationID != "" && succeeded[0].Key != DeliveryEventKey(env.UID, operationID, "succeeded"):
		add("the deploy.succeeded event has the key %q, want %q", succeeded[0].Key, DeliveryEventKey(env.UID, operationID, "succeeded"))
	}
	if len(state.Commands) != 1 {
		add("%d commands in the outbox, want one apply: %+v", len(state.Commands), state.Commands)
	} else {
		c := state.Commands[0]
		if c.Kind != "apply" || c.State != "acknowledged" {
			add("the command is %s %s, want an apply the cell acknowledged", c.Kind, c.State)
		}
		if c.Revision != 1 {
			add("the command carries revision %d, want 1", c.Revision)
		}
		if c.PlacementEpoch != env.PlacementEpoch {
			add("the command carries placement epoch %d, the environment's is %d", c.PlacementEpoch, env.PlacementEpoch)
		}
		if c.CellID != cell {
			add("the command went to %s, not %s", c.CellID, cell)
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// ReplayChangedNothing reports how after differs from before, read around a repetition of the
// same deploy request: the same revisions, the same operations and the same commands, by ID.
func ReplayChangedNothing(before, after DeliveryState) error {
	if before.Environment == nil || after.Environment == nil {
		return errors.New("the environment is not registered for delivery")
	}
	var problems []string
	if before.Environment.LastRevision != after.Environment.LastRevision {
		problems = append(problems, fmt.Sprintf("last_revision moved from %d to %d", before.Environment.LastRevision, after.Environment.LastRevision))
	}
	if !slices.Equal(before.Revisions, after.Revisions) {
		problems = append(problems, fmt.Sprintf("the revisions went from %v to %v", before.Revisions, after.Revisions))
	}
	ids := func(n int, id func(int) string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = id(i)
		}
		return out
	}
	if b, a := ids(len(before.Operations), func(i int) string { return before.Operations[i].ID }),
		ids(len(after.Operations), func(i int) string { return after.Operations[i].ID }); !slices.Equal(b, a) {
		problems = append(problems, fmt.Sprintf("the operations went from %v to %v", b, a))
	}
	if b, a := ids(len(before.Commands), func(i int) string { return before.Commands[i].ID }),
		ids(len(after.Commands), func(i int) string { return after.Commands[i].ID }); !slices.Equal(b, a) {
		problems = append(problems, fmt.Sprintf("the commands went from %v to %v", b, a))
	}
	if len(problems) > 0 {
		return errors.New("the repeated request changed the outbox: " + strings.Join(problems, "; "))
	}
	return nil
}

func int64Text(v *int64) string {
	if v == nil {
		return "NULL"
	}
	return strconv.FormatInt(*v, 10)
}

// uuidPattern is the text form of a UUID.
var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// BuildLog is the log GET /api/v1/builds/{id}/logs answers.
type BuildLog struct {
	Status  string `json:"status"`
	Entries []struct {
		Content string `json:"content"`
	} `json:"entries"`
}

// BuildLogOf reads a build's log.
func (e *Engine) BuildLogOf(ctx context.Context, buildID string) (BuildLog, error) {
	var log BuildLog
	err := e.json(ctx, http.MethodGet, "/api/v1/builds/"+url.PathEscape(buildID)+"/logs", nil, nil, &log)
	return log, err
}

// gitInLog matches what git prints, or what runs it, when a step clones or fetches: a build
// from an uploaded source has no reason to.
var gitInLog = regexp.MustCompile(`(?i)\bgit (clone|fetch|checkout|pull)\b|\bcloning into\b`)

// GitLinesOfBuildLog returns the lines of a build's log that show git at work. An empty log
// is an error: the absence would prove nothing.
func GitLinesOfBuildLog(log BuildLog) ([]string, error) {
	if len(log.Entries) == 0 {
		return nil, errors.New("the build's log has no line: it cannot show that git did not run")
	}
	var found []string
	for _, entry := range log.Entries {
		for _, line := range strings.Split(entry.Content, "\n") {
			if gitInLog.MatchString(line) {
				found = append(found, truncate(strings.TrimSpace(line), 200))
			}
		}
	}
	return found, nil
}

// missingResourceType is how kubectl says a cluster does not serve a resource at all.
const missingResourceType = `the server doesn't have a resource type`

// ArgoApplicationsOfTenant lists, on each context, the Argo CD Applications of tenantID: those
// with its tenant label or whose name starts with it, as the tenant controller names them
// ({tenant}-{project}-{environment}). A cluster without the Application resource has none.
func ArgoApplicationsOfTenant(ctx context.Context, kubectl Kubectl, contexts []string, tenantID string) ([]string, error) {
	var found []string
	for _, kubeContext := range contexts {
		out, err := kubectl(ctx, "--context", kubeContext, "get", "applications.argoproj.io", "-A", "-o", "json")
		if err != nil {
			if strings.Contains(err.Error(), missingResourceType) {
				continue
			}
			return nil, fmt.Errorf("%s: list the Argo CD Applications: %w", kubeContext, err)
		}
		names, err := applicationsOfTenant(out, tenantID)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", kubeContext, err)
		}
		for _, name := range names {
			found = append(found, kubeContext+"/"+name)
		}
	}
	return found, nil
}

func applicationsOfTenant(raw, tenantID string) ([]string, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name      string            `json:"name"`
				Namespace string            `json:"namespace"`
				Labels    map[string]string `json:"labels"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, fmt.Errorf("the Application list is not JSON: %w", err)
	}
	var names []string
	for _, item := range list.Items {
		m := item.Metadata
		if m.Labels["runtime.getloopscale.com/tenant"] == tenantID || strings.HasPrefix(m.Name, tenantID+"-") {
			names = append(names, m.Namespace+"/"+m.Name)
		}
	}
	return names, nil
}

// giteaRepositoriesScript prints, one per line, the repositories under Gitea's repository root
// (ROOT of [repository] in app.ini) whose name starts with $1, in any organization. It exits 3
// when app.ini names no root: an unread root would prove no absence.
const giteaRepositoriesScript = `root=$(awk -F' *= *' '/^\[repository\]/{s=1;next} /^\[/{s=0} s&&$1=="ROOT"{print $2}' /data/gitea/conf/app.ini)
[ -n "$root" ] && [ -d "$root" ] || { echo "no repository root in /data/gitea/conf/app.ini" >&2; exit 3; }
find "$root" -mindepth 2 -maxdepth 2 -name "$1*" -print`

// GiteaRepositoriesOfTenant lists the Gitea repositories whose name starts with tenantID, read
// in the Gitea pod's repository root on core.
func GiteaRepositoriesOfTenant(ctx context.Context, kubectl Kubectl, core, tenantID string) ([]string, error) {
	pod, err := kubectl(ctx, "--context", core, "-n", platformNamespace, "get", "pods", "-l", "app.kubernetes.io/name=gitea",
		"--field-selector=status.phase=Running", "-o", "jsonpath={.items[0].metadata.name}")
	if err != nil {
		return nil, fmt.Errorf("find the Gitea pod on %s: %w", core, err)
	}
	if strings.TrimSpace(pod) == "" {
		return nil, fmt.Errorf("no running Gitea pod in %s on %s: the absence of a repository cannot be read", platformNamespace, core)
	}
	out, err := kubectl(ctx, "--context", core, "-n", platformNamespace, "exec", strings.TrimSpace(pod), "-c", "gitea", "--",
		"sh", "-c", giteaRepositoriesScript, "sh", tenantID)
	if err != nil {
		return nil, fmt.Errorf("list the Gitea repositories of %s: %w", tenantID, err)
	}
	var repos []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			repos = append(repos, line)
		}
	}
	return repos, nil
}

// DeliveryNamespaceOf finds the one namespace of cell the tenant controller created for the
// environment environmentUID.
func DeliveryNamespaceOf(ctx context.Context, kubectl Kubectl, cell, environmentUID string) (string, error) {
	out, err := kubectl(ctx, "--context", cell, "get", "namespaces",
		"-l", deliveryNamespaceLabel+"=true,"+environmentUIDLabel+"="+environmentUID, "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return "", err
	}
	names := strings.Fields(out)
	if len(names) != 1 {
		return "", fmt.Errorf("%s has %d delivery namespaces of environment %s, want one: %v", cell, len(names), environmentUID, names)
	}
	return names[0], nil
}

// OperatorRelease is what the cell holds of an environment's EnvironmentRelease.
type OperatorRelease struct {
	UID              string
	EnvironmentUID   string
	Revision         int64
	ObservedRevision int64
	Ready            bool
}

// ParseOperatorRelease reads the JSON of one EnvironmentRelease.
func ParseOperatorRelease(raw string) (OperatorRelease, error) {
	var release struct {
		Kind     string `json:"kind"`
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
		Spec struct {
			Revision int64 `json:"revision"`
			Identity struct {
				EnvironmentUID string `json:"environmentUID"`
			} `json:"identity"`
		} `json:"spec"`
		Status struct {
			ObservedRevision int64 `json:"observedRevision"`
			Conditions       []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(raw), &release); err != nil {
		return OperatorRelease{}, fmt.Errorf("the EnvironmentRelease is not JSON: %w", err)
	}
	if release.Kind != "EnvironmentRelease" || release.Metadata.UID == "" {
		return OperatorRelease{}, fmt.Errorf("not an EnvironmentRelease: %s", truncate(raw, 200))
	}
	got := OperatorRelease{UID: release.Metadata.UID, EnvironmentUID: release.Spec.Identity.EnvironmentUID,
		Revision: release.Spec.Revision, ObservedRevision: release.Status.ObservedRevision}
	for _, c := range release.Status.Conditions {
		if c.Type == "Ready" {
			got.Ready = c.Status == "True"
		}
	}
	return got, nil
}

// ReadOperatorRelease reads the EnvironmentRelease of the environment in namespace on cell
// (operators/internal/deliveryagent.ReleaseName).
func ReadOperatorRelease(ctx context.Context, kubectl Kubectl, cell, namespace string) (OperatorRelease, error) {
	out, err := kubectl(ctx, "--context", cell, "-n", namespace, "get", "environmentreleases.runtime.getloopscale.com", "release", "-o", "json")
	if err != nil {
		return OperatorRelease{}, err
	}
	return ParseOperatorRelease(out)
}

// AtFirstRevision reports how the release differs from the first revision of environmentUID,
// observed and Ready.
func (r OperatorRelease) AtFirstRevision(environmentUID string) error {
	var problems []string
	if r.EnvironmentUID != environmentUID {
		problems = append(problems, fmt.Sprintf("it is of environment %q, not %s", r.EnvironmentUID, environmentUID))
	}
	if r.Revision != 1 {
		problems = append(problems, fmt.Sprintf("spec.revision is %d, want 1", r.Revision))
	}
	if r.ObservedRevision != 1 {
		problems = append(problems, fmt.Sprintf("the observed revision is %d, want 1", r.ObservedRevision))
	}
	if !r.Ready {
		problems = append(problems, "it is not Ready")
	}
	if len(problems) > 0 {
		return errors.New("the EnvironmentRelease: " + strings.Join(problems, "; "))
	}
	return nil
}

// OwnedDeployment is a Deployment of an app and the controller its owner references name.
type OwnedDeployment struct {
	Name            string
	UID             string
	CreatedAt       time.Time
	ControllerKind  string
	ControllerName  string
	ControllerUID   string
	ControllerGroup string
}

// ParseAppDeployments reads a Deployment list.
func ParseAppDeployments(raw string) ([]OwnedDeployment, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string    `json:"name"`
				UID               string    `json:"uid"`
				CreationTimestamp time.Time `json:"creationTimestamp"`
				OwnerReferences   []struct {
					APIVersion string `json:"apiVersion"`
					Kind       string `json:"kind"`
					Name       string `json:"name"`
					UID        string `json:"uid"`
					Controller *bool  `json:"controller"`
				} `json:"ownerReferences"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, fmt.Errorf("the Deployment list is not JSON: %w", err)
	}
	var out []OwnedDeployment
	for _, item := range list.Items {
		d := OwnedDeployment{Name: item.Metadata.Name, UID: item.Metadata.UID, CreatedAt: item.Metadata.CreationTimestamp}
		for _, ref := range item.Metadata.OwnerReferences {
			if ref.Controller != nil && *ref.Controller {
				group, _, _ := strings.Cut(ref.APIVersion, "/")
				d.ControllerKind, d.ControllerName, d.ControllerUID, d.ControllerGroup = ref.Kind, ref.Name, ref.UID, group
			}
		}
		out = append(out, d)
	}
	return out, nil
}

// OwnershipRootRef is what the journey reads of an OwnershipRoot.
type OwnershipRootRef struct {
	UID        string
	ReleaseUID string
	Revision   int64
}

// ParseOwnershipRoot reads the JSON of one OwnershipRoot.
func ParseOwnershipRoot(raw string) (OwnershipRootRef, error) {
	var root struct {
		Kind     string `json:"kind"`
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
		Spec struct {
			ReleaseUID string `json:"releaseUID"`
			Revision   int64  `json:"revision"`
		} `json:"spec"`
	}
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		return OwnershipRootRef{}, fmt.Errorf("the OwnershipRoot is not JSON: %w", err)
	}
	if root.Kind != "OwnershipRoot" {
		return OwnershipRootRef{}, fmt.Errorf("not an OwnershipRoot: %s", truncate(raw, 200))
	}
	return OwnershipRootRef{UID: root.Metadata.UID, ReleaseUID: root.Spec.ReleaseUID, Revision: root.Spec.Revision}, nil
}

// ControlledByRootOf reports why the Deployment is not controlled by root, an OwnershipRoot
// created for release.
func (d OwnedDeployment) ControlledByRootOf(root OwnershipRootRef, release OperatorRelease) error {
	switch {
	case d.ControllerKind != "OwnershipRoot" || d.ControllerGroup != "runtime.getloopscale.com":
		return fmt.Errorf("the Deployment %s is controlled by %s %q of group %q, not by an OwnershipRoot", d.Name, d.ControllerKind, d.ControllerName, d.ControllerGroup)
	case d.ControllerUID != root.UID:
		return fmt.Errorf("the Deployment %s names the root UID %s, the root %s has %s", d.Name, d.ControllerUID, d.ControllerName, root.UID)
	case root.ReleaseUID != release.UID:
		return fmt.Errorf("the root %s of the Deployment %s was created for the release %s, not the environment's %s", d.ControllerName, d.Name, root.ReleaseUID, release.UID)
	}
	return nil
}

// BarrierRecord is what the journey reads of an environment's barrier record.
type BarrierRecord struct {
	Generation int64
	Phase      string
	Pending    []string
	Resources  []string
}

// ParseBarrierRecord reads the ConfigMap of a barrier record (operators/internal/barrier,
// record.go): the generation, the phase, the pending attempts and the resources a write was
// admitted to, as group/version/resource.
func ParseBarrierRecord(raw string) (BarrierRecord, error) {
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &cm); err != nil {
		return BarrierRecord{}, fmt.Errorf("the barrier record is not JSON: %w", err)
	}
	generation, err := strconv.ParseInt(cm.Data["generation"], 10, 64)
	if err != nil {
		return BarrierRecord{}, fmt.Errorf("the barrier record's generation %q is not a number", cm.Data["generation"])
	}
	record := BarrierRecord{Generation: generation, Phase: cm.Data["phase"]}
	var resources []struct {
		Group    string `json:"group"`
		Version  string `json:"version"`
		Resource string `json:"resource"`
	}
	if err := json.Unmarshal([]byte(orDefault(cm.Data["resources"], "[]")), &resources); err != nil {
		return BarrierRecord{}, fmt.Errorf("the barrier record's resources are not JSON: %w", err)
	}
	for _, r := range resources {
		record.Resources = append(record.Resources, r.Group+"/"+r.Version+"/"+r.Resource)
	}
	for key := range cm.Data {
		if id, ok := strings.CutPrefix(key, "pending."); ok {
			record.Pending = append(record.Pending, id)
		}
	}
	slices.Sort(record.Pending)
	return record, nil
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// ParseLeaderGeneration reads the generation of the ConfigMap leaderGenerationConfigMap.
func ParseLeaderGeneration(raw string) (int64, error) {
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &cm); err != nil {
		return 0, fmt.Errorf("the leader generation is not JSON: %w", err)
	}
	generation, err := strconv.ParseInt(cm.Data["generation"], 10, 64)
	if err != nil || generation < 1 {
		return 0, fmt.Errorf("the leader generation %q is not a generation", cm.Data["generation"])
	}
	return generation, nil
}

// FencedByLeader reports why the record does not hold the operator's writes of the Deployment
// under the leader generation leader: open, at that generation, with nothing pending and the
// Deployments among the resources it admitted writes to.
func (r BarrierRecord) FencedByLeader(leader int64) error {
	var problems []string
	if r.Phase != "Open" {
		problems = append(problems, fmt.Sprintf("its phase is %q, not Open", r.Phase))
	}
	if r.Generation != leader {
		problems = append(problems, fmt.Sprintf("its generation is %d, the operator's leader generation is %d", r.Generation, leader))
	}
	if len(r.Pending) > 0 {
		problems = append(problems, fmt.Sprintf("writes %v are still pending", r.Pending))
	}
	if !slices.Contains(r.Resources, "apps/v1/deployments") {
		problems = append(problems, fmt.Sprintf("no write to apps/v1/deployments was admitted, only to %v", r.Resources))
	}
	if len(problems) > 0 {
		return errors.New("the barrier record: " + strings.Join(problems, "; "))
	}
	return nil
}

// ServicesControlledBy returns the names of the Services of a Service list whose controller
// is OwnershipRoot root: the Services of the workload instance the root holds.
func ServicesControlledBy(raw, root string) ([]string, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name            string `json:"name"`
				OwnerReferences []struct {
					Kind       string `json:"kind"`
					Name       string `json:"name"`
					Controller *bool  `json:"controller"`
				} `json:"ownerReferences"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, fmt.Errorf("the Service list is not JSON: %w", err)
	}
	var names []string
	for _, item := range list.Items {
		for _, ref := range item.Metadata.OwnerReferences {
			if ref.Controller != nil && *ref.Controller && ref.Kind == "OwnershipRoot" && ref.Name == root {
				names = append(names, item.Metadata.Name)
			}
		}
	}
	return names, nil
}

// PreviewRoutesTo returns, of an IngressRoute list, the routes on the preview entry point
// alone (the twins the cell derives to prove a candidate, cellapi.PreviewEntryPoint) that lead
// to one of services, as "<IngressRoute> -> <Service>".
func PreviewRoutesTo(raw string, services []string) ([]string, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				EntryPoints []string `json:"entryPoints"`
				Routes      []struct {
					Services []struct {
						Name string `json:"name"`
					} `json:"services"`
				} `json:"routes"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, fmt.Errorf("the IngressRoute list is not JSON: %w", err)
	}
	var found []string
	for _, item := range list.Items {
		if !slices.Equal(item.Spec.EntryPoints, []string{cellapi.PreviewEntryPoint}) {
			continue
		}
		for _, route := range item.Spec.Routes {
			for _, svc := range route.Services {
				if slices.Contains(services, svc.Name) {
					found = append(found, item.Metadata.Name+" -> "+svc.Name)
				}
			}
		}
	}
	return found, nil
}

// pullFailures are the reasons a container waits with when its image did not pull.
var pullFailures = []string{"ErrImagePull", "ImagePullBackOff", "InvalidImageName"}

// appRefusalResources are what WatchAppRefusals follows: the ReplicaSets, whose
// ReplicaFailure condition says the API server refused to create a pod (the signature policy
// among them), and the pods, whose containers wait with a pull failure.
var appRefusalResources = []struct{ kind, path string }{
	{"ReplicaSet", "/apis/apps/v1/replicasets"},
	{"Pod", "/api/v1/pods"},
}

// AppRefusalWatch follows the pods and ReplicaSets of an app on a cell and keeps every
// refusal or pull failure their status showed, by namespace, after they recovered too.
type AppRefusalWatch struct {
	cancel context.CancelFunc
	done   sync.WaitGroup
	mu     sync.Mutex
	seen   map[string][]string
	errs   []string
}

// WatchAppRefusals starts following, on cell and in every namespace, the pods and
// ReplicaSets labelled with app's name. It lists each resource, then watches it from the
// list's version, and a watch the server closes resumes from the last version it read, so
// every version of the objects is read. Start it before the deploy.
//
// The proof is the objects' own status. The Events of a refusal are best effort: a dropped
// Event would let a refused pod pass unseen (#1962).
func WatchAppRefusals(ctx context.Context, kubectl Kubectl, stream KubectlStream, cell, app string) *AppRefusalWatch {
	ctx, cancel := context.WithCancel(ctx)
	w := &AppRefusalWatch{cancel: cancel, seen: map[string][]string{}}
	selector := "labelSelector=" + url.QueryEscape(appNameLabel+"="+app)
	for _, r := range appRefusalResources {
		w.done.Add(1)
		go func() {
			defer w.done.Done()
			if err := w.follow(ctx, kubectl, stream, cell, r.kind, r.path, selector); err != nil && ctx.Err() == nil {
				w.mu.Lock()
				w.errs = append(w.errs, fmt.Sprintf("%ss on %s: %v", r.kind, cell, err))
				w.mu.Unlock()
			}
		}()
	}
	return w
}

// watchEvent is one event of a watch of the API server, or one item of a list.
type watchEvent struct {
	Type   string          `json:"type"`
	Object json.RawMessage `json:"object"`
}

func (w *AppRefusalWatch) follow(ctx context.Context, kubectl Kubectl, stream KubectlStream, cell, kind, path, selector string) error {
	out, err := kubectl(ctx, "--context", cell, "get", "--raw", path+"?"+selector)
	if err != nil {
		return err
	}
	var list struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return fmt.Errorf("the list is not JSON: %w", err)
	}
	if list.Metadata.ResourceVersion == "" {
		return errors.New("the list has no resourceVersion to watch from")
	}
	for _, item := range list.Items {
		if _, err := w.read(kind, item); err != nil {
			return err
		}
	}
	version := list.Metadata.ResourceVersion
	for ctx.Err() == nil {
		watch := path + "?" + selector + "&watch=1&allowWatchBookmarks=true&resourceVersion=" + url.QueryEscape(version)
		body, wait, err := stream(ctx, "--context", cell, "get", "--raw", watch)
		if err != nil {
			return err
		}
		decoder := json.NewDecoder(body)
		for {
			var event watchEvent
			if decoder.Decode(&event) != nil {
				break
			}
			if event.Type == "ERROR" {
				_ = body.Close()
				_ = wait()
				var status struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				}
				_ = json.Unmarshal(event.Object, &status)
				return fmt.Errorf("the watch from version %s ended with %d %s: what was written since is unknown", version, status.Code, status.Message)
			}
			v, err := w.read(kind, event.Object)
			if err != nil {
				_ = body.Close()
				_ = wait()
				return err
			}
			if v != "" {
				version = v
			}
		}
		_ = body.Close()
		if err := wait(); err != nil && ctx.Err() == nil {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(watchRestartPause):
		}
	}
	return nil
}

// read keeps the refusals one version of a pod or ReplicaSet shows and returns its version.
func (w *AppRefusalWatch) read(kind string, raw json.RawMessage) (string, error) {
	type container struct {
		Name  string `json:"name"`
		State struct {
			Waiting *struct {
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"waiting"`
		} `json:"state"`
	}
	var object struct {
		Metadata struct {
			Namespace       string `json:"namespace"`
			Name            string `json:"name"`
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Status struct {
			Conditions []struct {
				Type    string `json:"type"`
				Status  string `json:"status"`
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"conditions"`
			ContainerStatuses     []container `json:"containerStatuses"`
			InitContainerStatuses []container `json:"initContainerStatuses"`
		} `json:"status"`
	}
	if err := json.Unmarshal(raw, &object); err != nil {
		return "", fmt.Errorf("a %s is not JSON: %w", kind, err)
	}
	m := object.Metadata
	var found []string
	if kind == "ReplicaSet" {
		for _, c := range object.Status.Conditions {
			if c.Type == "ReplicaFailure" && c.Status == "True" {
				found = append(found, fmt.Sprintf("ReplicaSet %s/%s: %s: %s", m.Namespace, m.Name, c.Reason, truncate(c.Message, 200)))
			}
		}
	}
	for _, c := range append(object.Status.InitContainerStatuses, object.Status.ContainerStatuses...) {
		if c.State.Waiting != nil && slices.Contains(pullFailures, c.State.Waiting.Reason) {
			found = append(found, fmt.Sprintf("Pod %s/%s container %s: %s: %s", m.Namespace, m.Name, c.Name, c.State.Waiting.Reason, truncate(c.State.Waiting.Message, 200)))
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, f := range found {
		if !slices.Contains(w.seen[m.Namespace], f) {
			w.seen[m.Namespace] = append(w.seen[m.Namespace], f)
		}
	}
	return m.ResourceVersion, nil
}

// Refusals stops the watch and returns the refusals and pull failures it saw in namespace,
// or why it cannot say: a watch that failed may have missed one.
func (w *AppRefusalWatch) Refusals(namespace string) ([]string, error) {
	w.cancel()
	w.done.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.errs) > 0 {
		return w.seen[namespace], errors.New(strings.Join(w.errs, "; "))
	}
	return w.seen[namespace], nil
}

// PlatformTarget is an address of the platform a tenant app must not reach.
type PlatformTarget struct {
	What string
	Host string
	Port int
}

// PlatformTargetsOfCell lists what a cell with a delivery identity points at outside itself:
// OpenBao (Service secrets-system/openbao) and core's cell gateway (Service
// loop-runtime-system/loop-runtime-cell-gateway), each at its Service address and at every
// address of its EndpointSlices. A cell without them gives none, unless required: a cell that
// delivers by operator must have both.
func PlatformTargetsOfCell(ctx context.Context, kubectl Kubectl, cell string, required bool) ([]PlatformTarget, error) {
	var targets []PlatformTarget
	for _, svc := range []struct{ what, namespace, name string }{
		{"OpenBao", "secrets-system", "openbao"},
		{"the cell gateway", PlatformNamespace, CellGatewayService},
	} {
		out, err := kubectl(ctx, "--context", cell, "-n", svc.namespace, "get", "service", svc.name, "--ignore-not-found",
			"-o", `jsonpath={.spec.clusterIP} {.spec.ports[0].port}`)
		if err != nil {
			return nil, fmt.Errorf("%s: read Service %s/%s: %w", cell, svc.namespace, svc.name, err)
		}
		if strings.TrimSpace(out) == "" {
			if required {
				return nil, fmt.Errorf("%s delivers by operator but has no Service %s/%s", cell, svc.namespace, svc.name)
			}
			continue
		}
		parsed, err := hostPorts(out)
		if err != nil || len(parsed) != 1 {
			return nil, fmt.Errorf("%s: Service %s/%s has no address and port: %q", cell, svc.namespace, svc.name, out)
		}
		targets = append(targets, PlatformTarget{svc.what + "'s Service", parsed[0].Host, parsed[0].Port})
		out, err = kubectl(ctx, "--context", cell, "-n", svc.namespace, "get", "endpointslices", "--ignore-not-found",
			"-l", "kubernetes.io/service-name="+svc.name,
			"-o", `jsonpath={range .items[*]}{.ports[0].port}{range .endpoints[*]} {.addresses[0]}{end}{"\n"}{end}`)
		if err != nil {
			return nil, fmt.Errorf("%s: read the EndpointSlices of %s/%s: %w", cell, svc.namespace, svc.name, err)
		}
		endpoints, err := sliceAddresses(out)
		if err != nil || len(endpoints) == 0 {
			return nil, fmt.Errorf("%s: Service %s/%s points at no address: %q", cell, svc.namespace, svc.name, out)
		}
		for _, e := range endpoints {
			targets = append(targets, PlatformTarget{svc.what + " at", e.Host, e.Port})
		}
	}
	return targets, nil
}

// hostPorts reads lines of "<host> <port>".
func hostPorts(out string) ([]PlatformTarget, error) {
	var found []PlatformTarget
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		host, port, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			return nil, fmt.Errorf("not <host> <port>: %q", line)
		}
		n, err := strconv.Atoi(strings.TrimSpace(port))
		if err != nil || net.ParseIP(host) == nil {
			return nil, fmt.Errorf("not <host> <port>: %q", line)
		}
		found = append(found, PlatformTarget{Host: host, Port: n})
	}
	return found, nil
}

// sliceAddresses reads lines of "<port> <address>...", one per EndpointSlice.
func sliceAddresses(out string) ([]PlatformTarget, error) {
	var found []PlatformTarget
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return nil, fmt.Errorf("not <port> <address>...: %q", line)
		}
		port, err := strconv.Atoi(fields[0])
		if err != nil {
			return nil, fmt.Errorf("not <port> <address>...: %q", line)
		}
		for _, host := range fields[1:] {
			if net.ParseIP(host) == nil {
				return nil, fmt.Errorf("not an address: %q", host)
			}
			found = append(found, PlatformTarget{Host: host, Port: port})
		}
	}
	return found, nil
}

// WriteCLIProjectVersion writes the text the probe app answers on GET /version into the
// project the CLI deploys (WriteCLIProject).
func WriteCLIProjectVersion(dir, version string) error {
	if strings.TrimSpace(version) == "" {
		return errors.New("a versioned probe app needs a version")
	}
	return os.WriteFile(filepath.Join(dir, cliProjectIn, operatorDeployVersionFile), []byte(version+"\n"), 0o644)
}

// ProbeVersion asks the probe app at appURL for its version (GET /version).
func ProbeVersion(ctx context.Context, client *http.Client, appURL string) (int, string, error) {
	status, raw, err := getApp(ctx, client, strings.TrimRight(appURL, "/")+"/version")
	if err != nil || status != http.StatusOK {
		return status, "", err
	}
	var answer struct {
		Version *string `json:"version"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return status, "", fmt.Errorf("GET /version: the answer is not JSON: %w", err)
	}
	if answer.Version == nil {
		return status, "", nil
	}
	return status, *answer.Version, nil
}

// RecordedRequest is a request the recording proxy passed on, with the answer it got.
type RecordedRequest struct {
	Method         string
	Path           string
	ContentType    string
	IdempotencyKey string
	Body           []byte
	Status         int
	Answer         []byte
}

// RecordingProxy passes every request to the API at target and records those whose method
// and path match, with their answer. The CLI is pointed at it (LOOPSCALE_URL), so the journey
// knows the exact request the CLI sent, Idempotency-Key included, and can send it again. The
// Authorization header is passed on and never recorded.
type RecordingProxy struct {
	URL      string
	server   *http.Server
	listener net.Listener

	mu       sync.Mutex
	recorded []RecordedRequest
}

// recordedBodyLimit bounds what the proxy keeps of a recorded request or answer.
const recordedBodyLimit = 4 << 20

// StartRecordingProxy listens on 127.0.0.1 and records the requests record accepts.
func StartRecordingProxy(target string, record func(method, path string) bool) (*RecordingProxy, error) {
	upstream, err := url.Parse(strings.TrimRight(target, "/"))
	if err != nil || upstream.Scheme == "" || upstream.Host == "" {
		return nil, fmt.Errorf("the API address %q is not a URL", target)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen for the recording proxy: %w", err)
	}
	p := &RecordingProxy{URL: "http://" + listener.Addr().String(), listener: listener}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(upstream)
			r.Out.Host = upstream.Host
		},
		// Server-sent events of a deploy pass at once.
		FlushInterval: -1,
	}
	proxy.ModifyResponse = func(resp *http.Response) error {
		req := resp.Request
		if req == nil || !record(req.Method, strings.TrimPrefix(req.URL.Path, upstream.Path)) {
			return nil
		}
		answer, err := io.ReadAll(io.LimitReader(resp.Body, recordedBodyLimit))
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(answer))
		body, _ := req.Context().Value(recordedBodyKey{}).([]byte)
		p.mu.Lock()
		p.recorded = append(p.recorded, RecordedRequest{
			Method: req.Method, Path: strings.TrimPrefix(req.URL.Path, upstream.Path),
			ContentType: req.Header.Get("Content-Type"), IdempotencyKey: req.Header.Get("Idempotency-Key"),
			Body: body, Status: resp.StatusCode, Answer: answer,
		})
		p.mu.Unlock()
		return nil
	}
	p.server = &http.Server{
		ReadHeaderTimeout: 30 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if record(r.Method, r.URL.Path) {
				body, err := io.ReadAll(io.LimitReader(r.Body, recordedBodyLimit+1))
				if err != nil || len(body) > recordedBodyLimit {
					http.Error(w, "the recording proxy could not read the request", http.StatusBadGateway)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				r.ContentLength = int64(len(body))
				r = r.WithContext(context.WithValue(r.Context(), recordedBodyKey{}, body))
			}
			proxy.ServeHTTP(w, r)
		}),
	}
	go func() { _ = p.server.Serve(listener) }()
	return p, nil
}

type recordedBodyKey struct{}

// Recorded returns the requests recorded so far.
func (p *RecordingProxy) Recorded() []RecordedRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.recorded)
}

// Close stops the proxy.
func (p *RecordingProxy) Close(ctx context.Context) error { return p.server.Shutdown(ctx) }

// IsBuildSubmission matches the CLI's build submission, POST /api/v1/builds.
func IsBuildSubmission(method, path string) bool {
	return method == http.MethodPost && path == "/api/v1/builds"
}

// Repeat sends a recorded request again, with its body, content type and Idempotency-Key, and
// returns the status and the answer.
func (e *Engine) Repeat(ctx context.Context, r RecordedRequest) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, r.Method, e.base+r.Path, bytes.NewReader(r.Body))
	if err != nil {
		return 0, nil, fmt.Errorf("build %s %s: %w", r.Method, r.Path, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("Content-Type", r.ContentType)
	req.Header.Set("Idempotency-Key", r.IdempotencyKey)
	resp, err := e.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s: %w", r.Method, r.Path, err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, recordedBodyLimit))
	return resp.StatusCode, answer, err
}

// SubmittedBuildID reads build_id from the answer of a build submission.
func SubmittedBuildID(answer []byte) (string, error) {
	var submitted struct {
		BuildID string `json:"build_id"`
	}
	if err := json.Unmarshal(answer, &submitted); err != nil {
		return "", fmt.Errorf("the build submission's answer is not JSON: %w: %s", err, truncate(string(answer), 200))
	}
	if submitted.BuildID == "" {
		return "", fmt.Errorf("the build submission answered no build_id: %s", truncate(string(answer), 200))
	}
	return submitted.BuildID, nil
}

// TenantDeliveryEnvironment is the delivery record the API wrote for one environment on its
// Tenant: the UUID the outbox gave it and the cell it is placed on.
type TenantDeliveryEnvironment struct {
	UID    string
	CellID string
}

// ParseTenantDeliveryEnvironment reads, from a Tenant as JSON, the delivery record of project's
// environment. An environment the Tenant does not list, or one created on the GitOps path
// (no delivery record), is an error.
func ParseTenantDeliveryEnvironment(tenantJSON, project, environment string) (TenantDeliveryEnvironment, error) {
	var tenant struct {
		Spec struct {
			Environments []struct {
				Name     string `json:"name"`
				Project  string `json:"project"`
				Delivery *struct {
					Identity struct {
						EnvironmentUID string `json:"environmentUID"`
					} `json:"identity"`
					CellID string `json:"cellID"`
				} `json:"delivery"`
			} `json:"environments"`
		} `json:"spec"`
	}
	if err := json.Unmarshal([]byte(tenantJSON), &tenant); err != nil {
		return TenantDeliveryEnvironment{}, fmt.Errorf("the Tenant is not JSON: %w", err)
	}
	for _, e := range tenant.Spec.Environments {
		if e.Project != project || e.Name != environment {
			continue
		}
		if e.Delivery == nil {
			return TenantDeliveryEnvironment{}, fmt.Errorf("the Tenant's %s/%s has no delivery record: it was created on the GitOps path", project, environment)
		}
		got := TenantDeliveryEnvironment{UID: e.Delivery.Identity.EnvironmentUID, CellID: e.Delivery.CellID}
		if !uuidPattern.MatchString(got.UID) || got.CellID == "" {
			return got, fmt.Errorf("the delivery record of %s/%s names environment %q on cell %q", project, environment, got.UID, got.CellID)
		}
		return got, nil
	}
	return TenantDeliveryEnvironment{}, fmt.Errorf("the Tenant lists no environment %s/%s", project, environment)
}

// TenantDeliveryEnvironmentOf reads the delivery record of project's environment from the
// Tenant tenantID on core.
func TenantDeliveryEnvironmentOf(ctx context.Context, kubectl Kubectl, core, tenantID, project, environment string) (TenantDeliveryEnvironment, error) {
	out, err := kubectl(ctx, "--context", core, "-n", platformNamespace, "get", "tenants.runtime.getloopscale.com", tenantID, "-o", "json")
	if err != nil {
		return TenantDeliveryEnvironment{}, fmt.Errorf("read the Tenant %s on %s: %w", tenantID, core, err)
	}
	return ParseTenantDeliveryEnvironment(out, project, environment)
}

// ReportCleanupFailures writes each failure of a journey's clean up to w, one line each, and
// returns them joined. Ginkgo prints an AfterAll failure that follows a failed step only with
// -vv, so the lines are what the validate group's output keeps of it.
func ReportCleanupFailures(w io.Writer, journey string, failures []error) error {
	for _, err := range failures {
		if err != nil {
			fmt.Fprintf(w, "%s clean up: %v\n", journey, err)
		}
	}
	return errors.Join(failures...)
}
