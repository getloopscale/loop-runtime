// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// scriptedMapper answers RESTMapping for each version from a script, one answer per call,
// the last answer repeated: "" for no kind, any other value for the plural it maps to.
type scriptedMapper struct {
	meta.RESTMapper
	script map[string][]string
	calls  map[string]int
}

func (m *scriptedMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	v := versions[0]
	answers := m.script[v]
	answer := answers[min(m.calls[v], len(answers)-1)]
	m.calls[v]++
	if answer == "" {
		return nil, &meta.NoKindMatchError{GroupKind: gk, SearchedVersions: versions}
	}
	return &meta.RESTMapping{Resource: schema.GroupVersionResource{Group: gk.Group, Version: v, Resource: answer}}, nil
}

// An installed definition is one a client can write at once (#1344): awaitCRD returns only
// once the definition is Established and every served version maps to the definition's own
// plural, however many lookups that takes, and each version on its own.
func TestADefinitionIsInstalledOnceEachServedVersionMaps(t *testing.T) {
	established := func(c *apiextensionsv1.CustomResourceDefinition) error {
		c.Status.Conditions = []apiextensionsv1.CustomResourceDefinitionCondition{{Type: apiextensionsv1.Established, Status: apiextensionsv1.ConditionTrue}}
		return nil
	}
	crd := func() *apiextensionsv1.CustomResourceDefinition {
		return &apiextensionsv1.CustomResourceDefinition{Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "mapped.barrier.test", Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "widgetlists", Kind: "WidgetList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true}, {Name: "v2", Served: true}, {Name: "v3", Served: false}},
		}}
	}
	for _, c := range []struct {
		name   string
		script map[string][]string
		calls  map[string]int // the lookups awaitCRD makes before it returns, per version
	}{
		{"discovery serves the kind on the second lookup",
			map[string][]string{"v1": {"", "widgetlists"}, "v2": {"widgetlists"}}, map[string]int{"v1": 2, "v2": 2}},
		{"the kind maps to another resource's list first",
			map[string][]string{"v1": {"widgets", "widgets", "widgetlists"}, "v2": {"widgetlists"}}, map[string]int{"v1": 3, "v2": 3}},
		{"one served version is discovered later than the other",
			map[string][]string{"v1": {"widgetlists"}, "v2": {"", "", "", "widgetlists"}}, map[string]int{"v1": 4, "v2": 4}},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := &scriptedMapper{script: c.script, calls: map[string]int{}}
			if err := awaitCRD(established, m, crd(), time.Minute, time.Millisecond); err != nil {
				t.Fatal(err)
			}
			for v, want := range c.calls {
				if m.calls[v] != want {
					t.Errorf("version %s was looked up %d times, want %d: awaitCRD returned before every served version mapped", v, m.calls[v], want)
				}
			}
			if m.calls["v3"] != 0 {
				t.Errorf("the version that is not served was looked up %d times", m.calls["v3"])
			}
		})
	}
	m := &scriptedMapper{script: map[string][]string{"v1": {"widgets"}, "v2": {"widgetlists"}}, calls: map[string]int{}}
	err := awaitCRD(established, m, crd(), 20*time.Millisecond, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "maps to resource widgets") {
		t.Errorf("a kind that never maps to its own plural: %v, want the deadline's error", err)
	}
}
