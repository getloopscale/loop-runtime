// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// The environment deletion journey deletes an environment the cell operator delivers and then
// looks at the cell for what is left of it. These are the cell reads it makes: the selector of
// the environment, taken from the labels the cell put on its namespace before the deletion; the
// namespaces that selector matched; which of them the cell still has; and every object of any
// listable type that still carries the labels. Each read that fails is an error, never "nothing
// left": a check that could not look must not pass.

// EnvironmentLabelKey and TenantLabelKey are the labels the cell puts on the namespaces of an
// environment (operators/internal/constants/labels.go).
const (
	EnvironmentLabelKey = "runtime.getloopscale.com/environment"
	TenantLabelKey      = "runtime.getloopscale.com/tenant"
)

// EnvironmentSelector reads the namespace of an environment on its cell and returns the label
// selector of everything that belongs to the environment: its environment label and its tenant
// label, as the namespace carries them. Both terms are needed. On the GitOps path the
// environment label holds the environment's name (operators/internal/environment/
// environment_quota.go), which the other tenants of the cell share, so the environment label
// alone would match their objects too.
func EnvironmentSelector(ctx context.Context, kubectl Kubectl, cell, namespace string) (string, error) {
	out, err := kubectl(ctx, "--context", cell, "get", "namespace", namespace, "-o", "json")
	if err != nil {
		return "", fmt.Errorf("read the namespace %s on %s: %w", namespace, cell, err)
	}
	var ns struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(out), &ns); err != nil {
		return "", fmt.Errorf("the namespace %s on %s is not JSON: %w", namespace, cell, err)
	}
	terms := make([]string, 0, 2)
	for _, key := range []string{EnvironmentLabelKey, TenantLabelKey} {
		value := ns.Metadata.Labels[key]
		if value == "" {
			return "", fmt.Errorf("the namespace %s on %s has no %s label: the journey cannot tell its environment's objects from the cell's others", namespace, cell, key)
		}
		terms = append(terms, key+"="+value)
	}
	return strings.Join(terms, ","), nil
}

// EnvironmentNamespaces lists, sorted, the namespaces of the cell that selector matches.
func EnvironmentNamespaces(ctx context.Context, kubectl Kubectl, cell, selector string) ([]string, error) {
	out, err := kubectl(ctx, "--context", cell, "get", "namespaces", "-l", selector, "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("list the namespaces of %s on %s: %w", selector, cell, err)
	}
	items, err := listedObjects(out)
	if err != nil {
		return nil, fmt.Errorf("the namespaces of %s on %s: %w", selector, cell, err)
	}
	names := make([]string, 0, len(items))
	for _, item := range items {
		names = append(names, item.Metadata.Name)
	}
	sort.Strings(names)
	return names, nil
}

// NamespacesLeft returns, as "<name> (<phase>)", the namespaces of names that the cell still
// has. A namespace in Terminating is still there; only one the cell answers nothing for is gone.
func NamespacesLeft(ctx context.Context, kubectl Kubectl, cell string, names []string) ([]string, error) {
	var left []string
	for _, name := range names {
		out, err := kubectl(ctx, "--context", cell, "get", "namespace", name, "--ignore-not-found", "-o", "json")
		if err != nil {
			return nil, fmt.Errorf("read the namespace %s on %s: %w", name, cell, err)
		}
		if strings.TrimSpace(out) == "" {
			continue
		}
		var ns struct {
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		}
		if err := json.Unmarshal([]byte(out), &ns); err != nil {
			return nil, fmt.Errorf("the namespace %s on %s is not JSON: %w", name, cell, err)
		}
		left = append(left, fmt.Sprintf("%s (%s)", name, ns.Status.Phase))
	}
	return left, nil
}

// LabelledObjects lists, sorted as "<Kind> <namespace>/<name>" (or "<Kind> <name>" for an object
// of no namespace), every object of the cell that selector matches, of every type the cell
// can list, in every namespace. The types come from a full discovery, so a type the journey has
// never heard of is listed too. A discovery that fails or lists no type, and a listing that
// fails, are errors.
func LabelledObjects(ctx context.Context, kubectl Kubectl, cell, selector string) ([]string, error) {
	if strings.TrimSpace(selector) == "" {
		return nil, fmt.Errorf("no label selector: it would select every object of %s", cell)
	}
	out, err := kubectl(ctx, "--context", cell, "api-resources", "--verbs=list", "-o", "name")
	if err != nil {
		return nil, fmt.Errorf("discover the types of %s, so the listing would be incomplete: %w", cell, err)
	}
	types := strings.Fields(out)
	if len(types) == 0 {
		return nil, fmt.Errorf("the discovery of %s listed no type", cell)
	}
	out, err = kubectl(ctx, "--context", cell, "get", strings.Join(types, ","), "-A", "-l", selector, "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("list the objects of %s on %s: %w", selector, cell, err)
	}
	items, err := listedObjects(out)
	if err != nil {
		return nil, fmt.Errorf("the objects of %s on %s: %w", selector, cell, err)
	}
	found := make([]string, 0, len(items))
	for _, item := range items {
		if item.Metadata.Namespace == "" {
			found = append(found, item.Kind+" "+item.Metadata.Name)
			continue
		}
		found = append(found, item.Kind+" "+item.Metadata.Namespace+"/"+item.Metadata.Name)
	}
	sort.Strings(found)
	return found, nil
}

// LabelledObjectsOnCells runs LabelledObjects on each cell and returns what it finds as
// "<cell>: <Kind> <namespace>/<name>", in the order of cells. A deleted environment must leave
// nothing on any cell of the run, not only on the one that delivered it. No cell, and a cell that
// cannot be read, are errors: either would report a deletion clean without having looked.
func LabelledObjectsOnCells(ctx context.Context, kubectl Kubectl, cells []string, selector string) ([]string, error) {
	if len(cells) == 0 {
		return nil, fmt.Errorf("no cell to look on for %s: set %s to the kubectl contexts of the cells", selector, CellContextsEnv)
	}
	var found []string
	for _, cell := range cells {
		objects, err := LabelledObjects(ctx, kubectl, cell, selector)
		if err != nil {
			return nil, err
		}
		for _, object := range objects {
			found = append(found, cell+": "+object)
		}
	}
	return found, nil
}

type listedObject struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
}

// listedObjects decodes the items of a kubectl list.
func listedObjects(out string) ([]listedObject, error) {
	var list struct {
		Items *[]listedObject `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("the list is not JSON: %w", err)
	}
	if list.Items == nil {
		return nil, fmt.Errorf("the answer is not a list")
	}
	return *list.Items, nil
}

// DeleteEnvironment deletes one environment of a project and returns once the API reports the
// deletion done (DELETE /api/v1/projects/{name}/environments/{env}, answered with 202 and the
// deletion to follow). Unlike DeleteProject, which a clean-up calls, a 404 is a failure: the
// journey deletes an environment it deployed, and a deletion of nothing would pass. ctx bounds
// the wait, and a deletion still running when it ends is reported with its step and last error.
func (e *Engine) DeleteEnvironment(ctx context.Context, project, environment string) error {
	path := "/api/v1/projects/" + url.PathEscape(project) + "/environments/" + url.PathEscape(environment)
	var deletion projectDeletion
	if err := e.json(ctx, http.MethodDelete, path, idempotencyKey(), nil, &deletion); err != nil {
		return err
	}
	if deletion.State == "deleted" {
		return nil
	}
	if deletion.StatusURL == "" {
		return fmt.Errorf("DELETE %s answered state %q and no status_url: there is no deletion to follow", path, deletion.State)
	}
	for deletion.State != "deleted" {
		select {
		case <-ctx.Done():
			return fmt.Errorf("the deletion of environment %s of project %s did not finish (step %q, last error %q): %w",
				environment, project, deletion.Step, deletion.LastError, ctx.Err())
		case <-time.After(e.deletionPoll):
		}
		var current projectDeletion
		if err := e.json(ctx, http.MethodGet, deletion.StatusURL, nil, nil, &current); err != nil {
			if ctx.Err() != nil {
				continue // reported with the last state read
			}
			return fmt.Errorf("follow the deletion of environment %s of project %s: %w", environment, project, err)
		}
		current.StatusURL = deletion.StatusURL
		deletion = current
	}
	return nil
}

// JWTTenant is the tenant_id claim of a JWT, read without checking the signature. The console
// creates the team when it exchanges the session, so the journey knows the team before it has a
// project, and pins it to cell-1 before production exists.
func JWTTenant(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("the token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return "", fmt.Errorf("decode the JWT payload: %w", err)
	}
	var claims struct {
		TenantID string `json:"tenant_id"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", fmt.Errorf("read the JWT claims: %w", err)
	}
	if claims.TenantID == "" {
		return "", errors.New("the JWT has no tenant_id claim")
	}
	return claims.TenantID, nil
}

// RefusalCode is the HTTP status and the body's code of a refusal of the engine; ok is false
// for an error that is no refusal. A body that is not JSON has the status and no code.
func RefusalCode(err error) (status int, code string, ok bool) {
	var refusal *EngineRefusal
	if !errors.As(err, &refusal) {
		return 0, "", false
	}
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal([]byte(refusal.Body), &body) // a body that is not JSON has no code
	return refusal.Status, body.Code, true
}

// RemovedApp is the answer to the removal of an app: the operation that removes it.
type RemovedApp struct {
	OperationID string `json:"operation_id"`
	Kind        string `json:"kind"`
}

// RemoveApp removes one app from an environment (DELETE
// /api/v1/projects/{name}/environments/{env}/apps/{app}, answered with 202 and the operation).
// An answer that names no operation, or an operation of another kind, is an error.
func (e *Engine) RemoveApp(ctx context.Context, project, environment, app string) (RemovedApp, error) {
	path := "/api/v1/projects/" + url.PathEscape(project) + "/environments/" + url.PathEscape(environment) + "/apps/" + url.PathEscape(app)
	var removed RemovedApp
	if err := e.json(ctx, http.MethodDelete, path, idempotencyKey(), nil, &removed); err != nil {
		return RemovedApp{}, err
	}
	if removed.OperationID == "" || removed.Kind != "remove_app" {
		return RemovedApp{}, fmt.Errorf("DELETE %s answered operation %q of kind %q, want a remove_app operation", path, removed.OperationID, removed.Kind)
	}
	return removed, nil
}

// EnvironmentDetail is what GET /api/v1/environments/{name} says of an environment: its delivery
// state and its apps.
type EnvironmentDetail struct {
	State string            `json:"state"`
	Apps  []json.RawMessage `json:"apps"`
}

// Environment reads one environment of a project. An answer without the apps list is an error, so
// it never reads as an environment with no apps.
func (e *Engine) Environment(ctx context.Context, project, environment string) (EnvironmentDetail, error) {
	path := "/api/v1/environments/" + url.PathEscape(environment) + "?project=" + url.QueryEscape(project)
	var detail EnvironmentDetail
	if err := e.json(ctx, http.MethodGet, path, nil, nil, &detail); err != nil {
		return EnvironmentDetail{}, err
	}
	if detail.Apps == nil {
		return EnvironmentDetail{}, fmt.Errorf("GET %s answered no apps list", path)
	}
	return detail, nil
}

// DeletedEnvironment checks that the status of an environment says it was deleted: 404 with the
// code ENVIRONMENT_DELETED and the time of the deletion. A deletion still pending is an error
// that names the cells it waits on, and any other answer is an error with what it said.
func (e *Engine) DeletedEnvironment(ctx context.Context, project, environment string) error {
	path := "/api/v1/projects/" + url.PathEscape(project) + "/status?env=" + url.QueryEscape(environment)
	var status struct {
		Deletion *struct {
			State        string   `json:"state"`
			CellsPending []string `json:"cells_pending"`
		} `json:"deletion"`
	}
	err := e.json(ctx, http.MethodGet, path, nil, nil, &status)
	if err == nil {
		if status.Deletion != nil {
			return fmt.Errorf("GET %s: the deletion is %s, waiting on %v", path, status.Deletion.State, status.Deletion.CellsPending)
		}
		return fmt.Errorf("GET %s answered 200 with no deletion: the environment is still there", path)
	}
	code, refusalCode, ok := RefusalCode(err)
	if !ok || code != http.StatusNotFound || refusalCode != "ENVIRONMENT_DELETED" {
		return fmt.Errorf("the status of a deleted environment is not 404 ENVIRONMENT_DELETED: %w", err)
	}
	var refusal *EngineRefusal
	errors.As(err, &refusal)
	var deleted struct {
		DeletedAt string `json:"deleted_at"`
	}
	if json.Unmarshal([]byte(refusal.Body), &deleted) != nil || deleted.DeletedAt == "" {
		return fmt.Errorf("GET %s answered ENVIRONMENT_DELETED without deleted_at: %s", path, refusal.Body)
	}
	return nil
}

// TenantDeletionRequest is the answer to the deletion of a team: it waits for its grace period.
type TenantDeletionRequest struct {
	TenantID   string `json:"tenant_id"`
	Status     string `json:"status"`
	GraceUntil string `json:"grace_until"`
}

// RequestTenantDeletion asks for the deletion of a team (DELETE /api/v1/tenants/{id}, answered
// with 202). An answer whose status is not pending_deletion is an error.
func (e *Engine) RequestTenantDeletion(ctx context.Context, id string) (TenantDeletionRequest, error) {
	path := "/api/v1/tenants/" + url.PathEscape(id)
	var request TenantDeletionRequest
	if err := e.json(ctx, http.MethodDelete, path, idempotencyKey(), nil, &request); err != nil {
		return TenantDeletionRequest{}, err
	}
	if request.Status != "pending_deletion" {
		return TenantDeletionRequest{}, fmt.Errorf("DELETE %s answered status %q, want pending_deletion", path, request.Status)
	}
	return request, nil
}

// TenantDeletionStatus reads where the deletion of a team is (GET /api/v1/tenants/{id}/deletion):
// pending_deletion, deleting or deleted. A team that is gone (410 TENANT_DELETED) is deleted. Any
// other state or refusal is an error.
func (e *Engine) TenantDeletionStatus(ctx context.Context, id string) (string, error) {
	path := "/api/v1/tenants/" + url.PathEscape(id) + "/deletion"
	var deletion struct {
		Status string `json:"status"`
	}
	err := e.json(ctx, http.MethodGet, path, nil, nil, &deletion)
	if err != nil {
		if status, code, ok := RefusalCode(err); ok && status == http.StatusGone && code == "TENANT_DELETED" {
			return "deleted", nil
		}
		return "", err
	}
	switch deletion.Status {
	case "pending_deletion", "deleting", "deleted":
		return deletion.Status, nil
	default:
		return "", fmt.Errorf("GET %s answered status %q, which is no state of a deletion", path, deletion.Status)
	}
}

// EnvironmentEvent is the identity of one platform event about an environment, as its payload
// carries it: the environment's uid and the operation. loop-runtime keys the event by them
// (delivery/<environment_uid>/<operation_id>/<transition>), and loop-console sends neither the
// event's id nor that key to a receiver (its Idempotency-Key names the delivery).
type EnvironmentEvent struct {
	EnvironmentUID string
	OperationID    string
	Project        string
	Environment    string
}

// DistinctEnvironmentEvents returns, sorted, the distinct events of eventType among the
// deliveries the receiver logged with marker. Deliveries of one event count once. A delivery of
// the type whose body does not identify its event is an error, never left out: it may be the
// second event.
func DistinctEnvironmentEvents(received []ReceivedWebhook, marker, eventType string) ([]EnvironmentEvent, error) {
	seen := map[EnvironmentEvent]bool{}
	var events []EnvironmentEvent
	for _, r := range received {
		if r.Marker != marker || r.Event != eventType {
			continue
		}
		body, err := r.Body()
		if err != nil {
			return nil, fmt.Errorf("delivery %s: the body is not base64: %w", r.IdempotencyKey, err)
		}
		var payload struct {
			OperationID    string `json:"operation_id"`
			Project        string `json:"project"`
			Environment    string `json:"environment"`
			EnvironmentUID string `json:"environment_uid"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, fmt.Errorf("delivery %s: the body is not JSON: %w", r.IdempotencyKey, err)
		}
		if payload.OperationID == "" || payload.EnvironmentUID == "" {
			return nil, fmt.Errorf("delivery %s of %s names no operation_id or environment_uid: %s", r.IdempotencyKey, eventType, truncate(string(body), 300))
		}
		event := EnvironmentEvent{EnvironmentUID: payload.EnvironmentUID, OperationID: payload.OperationID,
			Project: payload.Project, Environment: payload.Environment}
		if !seen[event] {
			seen[event] = true
			events = append(events, event)
		}
	}
	sort.Slice(events, func(i, j int) bool {
		if events[i].EnvironmentUID != events[j].EnvironmentUID {
			return events[i].EnvironmentUID < events[j].EnvironmentUID
		}
		return events[i].OperationID < events[j].OperationID
	})
	return events, nil
}

// OutboxDeletionProblems says what the outbox still lacks for a deleted environment, from a
// DeliveryReader's State: the environment kept and marked deleted, its active revision cleared
// (the pointer the API serves it by), and exactly one environment.deleted event. None is a
// deletion the outbox finished.
func OutboxDeletionProblems(state DeliveryState) []string {
	if state.Environment == nil {
		return []string{"the outbox has no delivery environment to read the deletion from"}
	}
	var problems []string
	e := state.Environment
	if !e.Deleted {
		problems = append(problems, "delivery environment "+e.UID+" is not marked deleted")
	}
	if e.ActiveRevision != nil {
		problems = append(problems, fmt.Sprintf("delivery environment %s still has active revision %d", e.UID, *e.ActiveRevision))
	}
	var deleted []string
	for _, ev := range state.Events {
		if ev.Type == "environment.deleted" {
			deleted = append(deleted, ev.Key)
		}
	}
	if len(deleted) != 1 {
		problems = append(problems, fmt.Sprintf("%d environment.deleted events for %s, want 1: %v", len(deleted), e.UID, deleted))
	}
	return problems
}
