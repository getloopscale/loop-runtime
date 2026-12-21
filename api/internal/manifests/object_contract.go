// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/getloopscale/loop-runtime/operators/api/objectcontract"
)

// The type matrix lives in operators/api/objectcontract, shared with the cell operator.
// These aliases keep the renderer's names.

type (
	KindInfo         = objectcontract.KindInfo
	Producer         = objectcontract.Producer
	ObjectOrigin     = objectcontract.ObjectOrigin
	ApplyPolicy      = objectcontract.ApplyPolicy
	Modality         = objectcontract.Modality
	FieldWrite       = objectcontract.FieldWrite
	FieldOwnership   = objectcontract.FieldOwnership
	HealthRule       = objectcontract.HealthRule
	HealthEvidence   = objectcontract.HealthEvidence
	DeletionRule     = objectcontract.DeletionRule
	ObjectContract   = objectcontract.ObjectContract
	ProducerEvidence = objectcontract.ProducerEvidence
	ObjectIdentity   = objectcontract.ObjectIdentity
)

const (
	ProducerRenderer                 = objectcontract.ProducerRenderer
	ProducerEnvironmentController    = objectcontract.ProducerEnvironmentController
	ProducerSecretSync               = objectcontract.ProducerSecretSync
	ProducerKubernetes               = objectcontract.ProducerKubernetes
	ProducerRollouts                 = objectcontract.ProducerRollouts
	ProducerKEDA                     = objectcontract.ProducerKEDA
	ProducerKEDAHTTP                 = objectcontract.ProducerKEDAHTTP
	ProducerCertManager              = objectcontract.ProducerCertManager
	ProducerExternalSecrets          = objectcontract.ProducerExternalSecrets
	OriginRenderer                   = objectcontract.OriginRenderer
	OriginPlatformController         = objectcontract.OriginPlatformController
	OriginDerived                    = objectcontract.OriginDerived
	ApplyServerSide                  = objectcontract.ApplyServerSide
	ApplyCreateOnly                  = objectcontract.ApplyCreateOnly
	ApplyNone                        = objectcontract.ApplyNone
	ModalityAlways                   = objectcontract.ModalityAlways
	ScalingManual                    = objectcontract.ScalingManual
	ScalingAutoscaled                = objectcontract.ScalingAutoscaled
	ScalingHandoff                   = objectcontract.ScalingHandoff
	DeliveryDirect                   = objectcontract.DeliveryDirect
	DeliveryCanary                   = objectcontract.DeliveryCanary
	WriteEveryApply                  = objectcontract.WriteEveryApply
	WriteOnCreate                    = objectcontract.WriteOnCreate
	WriteHandoff                     = objectcontract.WriteHandoff
	WriteNever                       = objectcontract.WriteNever
	ManagerCellOperator              = objectcontract.ManagerCellOperator
	ManagerScaleHandoff              = objectcontract.ManagerScaleHandoff
	HealthRolloutHealthy             = objectcontract.HealthRolloutHealthy
	HealthDeploymentAvailable        = objectcontract.HealthDeploymentAvailable
	HealthExists                     = objectcontract.HealthExists
	HealthScaledObjectReady          = objectcontract.HealthScaledObjectReady
	HealthHTTPScaledObjectReady      = objectcontract.HealthHTTPScaledObjectReady
	HealthCertificateReady           = objectcontract.HealthCertificateReady
	HealthJobTerminal                = objectcontract.HealthJobTerminal
	HealthNotChecked                 = objectcontract.HealthNotChecked
	EvidenceObservedGeneration       = objectcontract.EvidenceObservedGeneration
	EvidenceRolloutPhase             = objectcontract.EvidenceRolloutPhase
	EvidenceUpdatedAvailable         = objectcontract.EvidenceUpdatedAvailable
	EvidenceContentApplied           = objectcontract.EvidenceContentApplied
	EvidenceReadyCondition           = objectcontract.EvidenceReadyCondition
	EvidenceNoScalerError            = objectcontract.EvidenceNoScalerError
	EvidenceTargetMatchesSpec        = objectcontract.EvidenceTargetMatchesSpec
	EvidenceAppliedSpecMatches       = objectcontract.EvidenceAppliedSpecMatches
	EvidenceHPAProjectionMatches     = objectcontract.EvidenceHPAProjectionMatches
	EvidenceAddOnScaledObjectMatches = objectcontract.EvidenceAddOnScaledObjectMatches
	EvidenceActivityMatchesSource    = objectcontract.EvidenceActivityMatchesSource
	EvidenceInterceptorRoutesHosts   = objectcontract.EvidenceInterceptorRoutesHosts
	EvidenceFunctionalRequest        = objectcontract.EvidenceFunctionalRequest
	EvidenceCertificateHosts         = objectcontract.EvidenceCertificateHosts
	EvidenceJobTerminal              = objectcontract.EvidenceJobTerminal
	DeleteBackground                 = objectcontract.DeleteBackground
	DeleteForegroundNoPods           = objectcontract.DeleteForegroundNoPods
	DeleteByOwner                    = objectcontract.DeleteByOwner
	DeleteAfterCertificate           = objectcontract.DeleteAfterCertificate
	DeleteNever                      = objectcontract.DeleteNever
)

var (
	ErrUnknownProducer = objectcontract.ErrUnknownProducer
	KindFor            = objectcontract.KindFor
	HealthEvidenceFor  = objectcontract.HealthEvidenceFor
	ContractFor        = objectcontract.ContractFor
	ResolveProducer    = objectcontract.ResolveProducer
	// objectContracts is the matrix, for the tests of the renderer.
	objectContracts = objectcontract.Contracts()
)

// ErrDuplicateObject: two documents of one set name the same REST object.
var ErrDuplicateObject = errors.New("manifests: two documents are the same object")

// IdentifyDocument decodes one manifest document and returns the REST
// identity of the object it describes, read from its structured fields. It
// refuses a document that is not exactly one object of a kind the registry
// knows, at a version the API serves, with a name and, for a namespaced kind,
// a namespace; and any identity field that is repeated, spelled in another
// case or not a string.
func IdentifyDocument(body []byte) (ObjectIdentity, schema.GroupVersionKind, error) {
	root, err := singleMapping(body)
	if err != nil {
		return ObjectIdentity{}, schema.GroupVersionKind{}, err
	}
	apiVersion, err := stringField(root, "apiVersion")
	if err != nil {
		return ObjectIdentity{}, schema.GroupVersionKind{}, err
	}
	kind, err := stringField(root, "kind")
	if err != nil {
		return ObjectIdentity{}, schema.GroupVersionKind{}, err
	}
	if apiVersion == "" || kind == "" {
		return ObjectIdentity{}, schema.GroupVersionKind{}, fmt.Errorf("manifests: document has no apiVersion or kind")
	}
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return ObjectIdentity{}, schema.GroupVersionKind{}, fmt.Errorf("manifests: apiVersion %q: %w", apiVersion, err)
	}
	gvk := gv.WithKind(kind)
	info, ok := KindFor(gvk.GroupKind())
	if !ok {
		return ObjectIdentity{}, gvk, fmt.Errorf("manifests: %s is not in the type matrix", gvk.GroupKind())
	}
	if !slices.Contains(info.ServedVersions, gv.Version) {
		return ObjectIdentity{}, gvk, fmt.Errorf("manifests: %s is not served at %s (served: %v)", gvk.GroupKind(), gv.Version, info.ServedVersions)
	}
	metadata, err := mappingField(root, "metadata")
	if err != nil {
		return ObjectIdentity{}, gvk, err
	}
	var name, namespace string
	if metadata != nil {
		if name, err = stringField(metadata, "name"); err != nil {
			return ObjectIdentity{}, gvk, err
		}
		if namespace, err = stringField(metadata, "namespace"); err != nil {
			return ObjectIdentity{}, gvk, err
		}
	}
	if name == "" {
		return ObjectIdentity{}, gvk, fmt.Errorf("manifests: %s has no metadata.name", gvk.GroupKind())
	}
	if info.Namespaced && namespace == "" {
		return ObjectIdentity{}, gvk, fmt.Errorf("manifests: %s %s has no metadata.namespace", gvk.GroupKind(), name)
	}
	return ObjectIdentity{
		Group: info.Group, Resource: info.Resource, Kind: info.Kind,
		Namespace: namespace, Name: name,
	}, gvk, nil
}

// singleMapping decodes body as a YAML stream that holds exactly one document
// whose root is a mapping.
func singleMapping(body []byte) (*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(body))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("manifests: the document is empty")
		}
		return nil, fmt.Errorf("manifests: document is not YAML: %w", err)
	}
	var next yaml.Node
	switch err := dec.Decode(&next); {
	case err == nil:
		return nil, fmt.Errorf("manifests: a document holds more than one object")
	case !errors.Is(err, io.EOF):
		return nil, fmt.Errorf("manifests: the stream after the first object is not YAML: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("manifests: document is not an object")
	}
	return doc.Content[0], nil
}

// field returns the value of key in a mapping, refusing a key that appears
// twice or that differs from key only in case (a JSON decoder that folds case
// would read it as key). Nil when absent.
func field(m *yaml.Node, key string) (*yaml.Node, error) {
	var found *yaml.Node
	for i := 0; i+1 < len(m.Content); i += 2 {
		k := m.Content[i]
		if k.Kind != yaml.ScalarNode || !strings.EqualFold(k.Value, key) {
			continue
		}
		if k.Value != key {
			return nil, fmt.Errorf("manifests: key %q differs from %q only in case", k.Value, key)
		}
		if found != nil {
			return nil, fmt.Errorf("manifests: key %q appears twice", key)
		}
		found = m.Content[i+1]
	}
	return found, nil
}

func stringField(m *yaml.Node, key string) (string, error) {
	v, err := field(m, key)
	if err != nil || v == nil {
		return "", err
	}
	if v.Kind != yaml.ScalarNode || v.ShortTag() != "!!str" {
		return "", fmt.Errorf("manifests: %s is not a string", key)
	}
	return v.Value, nil
}

func mappingField(m *yaml.Node, key string) (*yaml.Node, error) {
	v, err := field(m, key)
	if err != nil || v == nil {
		return nil, err
	}
	if v.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("manifests: %s is not a mapping", key)
	}
	return v, nil
}

// CheckUniqueObjects identifies every document and refuses the set when two
// of them name the same REST object, at any API versions, before anything is
// written.
func CheckUniqueObjects(docs []K8sDoc) ([]ObjectIdentity, error) {
	ids := make([]ObjectIdentity, 0, len(docs))
	seen := make(map[ObjectIdentity]int, len(docs))
	for i, doc := range docs {
		id, _, err := IdentifyDocument([]byte(doc.YAML))
		if err != nil {
			return nil, fmt.Errorf("manifests: document %d: %w", i, err)
		}
		if first, dup := seen[id]; dup {
			return nil, fmt.Errorf("%w: documents %d and %d are %s", ErrDuplicateObject, first, i, id)
		}
		seen[id] = i
		ids = append(ids, id)
	}
	return ids, nil
}
