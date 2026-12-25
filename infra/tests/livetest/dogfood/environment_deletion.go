// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/json"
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
