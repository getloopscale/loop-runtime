// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package celldelivery turns what the API renders into what the cell operator
// applies.
package celldelivery

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// The labels the cell's admission policy reads to tie an object to the
// environment its namespace is registered for.
const (
	TenantUIDLabel      = "runtime.getloopscale.com/tenant-uid"
	ProjectUIDLabel     = "runtime.getloopscale.com/project-uid"
	EnvironmentUIDLabel = "runtime.getloopscale.com/environment-uid"
)

var (
	// ErrNotOneObject is returned for a document that is not exactly one
	// Kubernetes object.
	ErrNotOneObject = errors.New("the document is not exactly one Kubernetes object")
	// ErrForeignNamespace is returned for an object rendered for another
	// namespace than the one being prepared.
	ErrForeignNamespace = errors.New("the object is not rendered for the target namespace")
	// ErrIdentityConflict is returned for an object that already names another
	// environment's UIDs.
	ErrIdentityConflict = errors.New("the object names another environment")
)

// Target is the namespace an object is prepared for and the environment the
// cell registered it to.
type Target struct {
	Namespace string
	Identity  loopruntimev1.EnvironmentIdentity
}

// Prepare decodes one rendered document and labels it with the environment's
// UIDs. The renderer names the environment by its tenant, project and
// environment names, which repeat across tenants; the cell's admission policy
// checks the platform's UUIDs. The object must already be rendered for the
// target namespace: preparation never moves an object.
func Prepare(doc []byte, target Target) (*unstructured.Unstructured, error) {
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(doc), 4096)
	obj := &unstructured.Unstructured{}
	if err := dec.Decode(&obj.Object); err != nil {
		return nil, fmt.Errorf("decode: %w: %w", ErrNotOneObject, err)
	}
	var extra map[string]any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: a second document follows %s %s", ErrNotOneObject, obj.GetKind(), obj.GetName())
	}
	if obj.GetAPIVersion() == "" || obj.GetKind() == "" || obj.GetName() == "" {
		return nil, fmt.Errorf("%w: apiVersion %q, kind %q, name %q", ErrNotOneObject, obj.GetAPIVersion(), obj.GetKind(), obj.GetName())
	}
	if ns := obj.GetNamespace(); ns != target.Namespace {
		return nil, fmt.Errorf("%s %s: rendered for namespace %q, preparing for %q: %w", obj.GetKind(), obj.GetName(), ns, target.Namespace, ErrForeignNamespace)
	}
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	for key, value := range map[string]string{
		TenantUIDLabel:      target.Identity.TenantUID,
		ProjectUIDLabel:     target.Identity.ProjectUID,
		EnvironmentUIDLabel: target.Identity.EnvironmentUID,
	} {
		if have, ok := labels[key]; ok && have != value {
			return nil, fmt.Errorf("%s %s: label %s is %q, the environment's is %q: %w", obj.GetKind(), obj.GetName(), key, have, value, ErrIdentityConflict)
		}
		labels[key] = value
	}
	obj.SetLabels(labels)
	return obj, nil
}
