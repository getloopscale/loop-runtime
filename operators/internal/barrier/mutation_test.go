// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The negative controls. Each mutant breaks one guard of the production code, through a
// go test -overlay so no file changes, and runs the tests that name the guard: each of them
// must fail. A mutant they all survive means the guard is not exercised.

type edit struct{ file, from, to string }

type mutant struct {
	name  string
	edits []edit
	// caughtBy are the tests that must fail with the mutant.
	caughtBy []string
}

var mutants = []mutant{
	{"a 5xx is a definite answer", []edit{{"evidence.go",
		"return (code >= 200 && code < 300) || (code >= 400 && code < 500 && code != 408)", "return code >= 200"}},
		[]string{"TestTimeoutIsNotProof", "TestAuditEvidenceNeedsOneDefiniteEndOfThisAttempt"}},
	{"absence of the object proves a CREATE", []edit{{"evidence.go",
		`if live == nil || a.UID == "" || live.GetUID() != a.UID {`, `if live != nil && live.GetUID() != a.UID {`},
		{"evidence.go", "ev.Kind, ev.UID = EvidenceStoredUID, live.GetUID()", "ev.Kind, ev.UID = EvidenceStoredUID, a.UID"}},
		[]string{"TestAbsenceReadBeforeStorageIsNotProof", "TestResolutionNeedsDeliveredEvidence", "TestLostAnswerEndsOnTheAuditLog"}},
	{"any object of the name proves a CREATE", []edit{{"evidence.go",
		`if live == nil || a.UID == "" || live.GetUID() != a.UID {`, `if live == nil || a.UID == "" {`},
		{"evidence.go", "ev.Kind, ev.UID = EvidenceStoredUID, live.GetUID()", "ev.Kind, ev.UID = EvidenceStoredUID, a.UID"}},
		[]string{"TestCreateOfAnotherObjectWithTheSameNameIsNotEvidence"}},
	{"the object's own UID proves an update", []edit{{"evidence.go",
		"if !e.Gone && e.UID == a.UID && e.ResourceVersion == a.ResourceVersion {", "if !e.Gone && e.UID != a.UID {"}},
		[]string{"TestPreexistingUIDNeverProvesAnUpdate", "TestNotFoundThroughAnotherVersionIsNotAbsence"}},
	{"a stored request the barrier did not name proves an attempt", []edit{{"evidence.go",
		"if end.Code < 300 && end.Annotations[AuditAnnotation] != a.ID {", "if false {"}},
		[]string{"TestAuditEvidenceNeedsOneDefiniteEndOfThisAttempt"}},
	{"the record is written unconditionally", []edit{{"record.go",
		"ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: Name(environment), ResourceVersion: r.version},",
		"ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: Name(environment)},"}},
		[]string{"TestAdmissionAfterCloseIsRefused", "TestResolutionLosesToAConcurrentAdmission"}},
	{"a closed environment admits", []edit{{"record.go", "if r.Phase != PhaseOpen {\n\t\t\treturn false, fmt.Errorf(\"%w: %s is %s\", ErrClosed",
		"if false {\n\t\t\treturn false, fmt.Errorf(\"%w: %s is %s\", ErrClosed"}},
		[]string{"TestAdmissionAfterCloseIsRefused", "TestEvidenceOfAnotherAttemptNeverEndsAPendingCreate"}},
	{"an older generation is admitted", []edit{{"record.go", "if a.Generation != r.Generation {", "if false {"}},
		[]string{"TestAttemptOfAnOlderGenerationIsRefused"}},
	{"the deletion does not wait for pending writes", []edit{{"record.go", "if !r.Drained() {", "if r.Phase == PhaseOpen {"}},
		[]string{"TestDeletionWaitsForEveryPendingWrite", "TestResolutionNeedsDeliveredEvidence"}},
	{"an update without a precondition is sent", []edit{{"writer.go", `if err != nil || rv == 0 || obj.GetUID() == "" {`, `if _, _ = rv, err; obj.GetUID() == "" {`}},
		[]string{"TestUpdateWithoutAPreconditionIsNeverSent"}},
	{"the object is read through the preferred version, and a 404 is absence", []edit{
		{"writer.go", "gvr := schema.GroupVersionResource{Group: a.Group, Version: a.Version, Resource: a.Resource}",
			"gvr, _ := w.Client.RESTMapper().ResourceFor(schema.GroupVersionResource{Group: a.Group, Resource: a.Resource})"},
		{"writer.go", "if apierrors.IsNotFound(err) {\n\t\treturn observation{unknown:", "if apierrors.IsNotFound(err) {\n\t\treturn observation{}, nil\n\t\treturn observation{unknown:"}},
		[]string{"TestNotFoundThroughAnotherVersionIsNotAbsence"}},
	// The listing the writer made before: a controller-runtime list of the object's kind with
	// "List" appended, which maps to whatever resource holds that kind.
	{"the listing derives its kind from the object's", []edit{
		{"writer.go", `metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"`, `metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"`},
		{"writer.go", `list, err := w.Dynamic.Resource(gvr).Namespace(a.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", a.Name).String(),
	})`, `_, _ = metav1.ListOptions{}, fields.Everything()
	gvk, err := w.Client.RESTMapper().KindFor(gvr)
	if err != nil {
		return observation{}, err
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	err = w.Client.List(ctx, list, client.InNamespace(a.Namespace), client.MatchingFields{"metadata.name": a.Name})`}},
		[]string{"TestListingReadsTheResourceOfTheAttempt"}},
	{"evidence of another attempt of the environment ends a pending one", []edit{{"record.go",
		"a, ok := r.Pending[ev.Attempt]\n\t\tif !ok {",
		"a, ok := r.Pending[ev.Attempt]\n\t\tfor id, p := range r.Pending {\n\t\t\tif !ok {\n\t\t\t\ta, ok, ev.Attempt = p, true, id\n\t\t\t}\n\t\t}\n\t\tif !ok {"}},
		[]string{"TestEvidenceOfAnotherAttemptNeverEndsAPendingCreate"}},
	{"the attempt is taken from the object", []edit{{"webhook.go", "gen, id, err := parseFieldManager(opts.FieldManager)",
		`gen, id, err := int64(1), obj.Metadata.Annotations["runtime.getloopscale.com/attempt"], error(nil)`}},
		[]string{"TestAttemptIdentityComesFromTheRequest"}},
}

func TestMutationsAreCaught(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("the mutation controls need the go command: %v", err)
	}
	sem := make(chan struct{}, 4)
	for _, m := range mutants {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			sem <- struct{}{}
			defer func() { <-sem }()
			replace := map[string]string{}
			mutated := map[string]string{}
			for _, e := range m.edits {
				src, ok := mutated[e.file]
				if !ok {
					b, err := os.ReadFile(filepath.Join(dir, e.file))
					if err != nil {
						t.Fatal(err)
					}
					src = string(b)
				}
				if n := strings.Count(src, e.from); n != 1 {
					t.Fatalf("%s holds %d copies of the guard %q: update the mutant with the code", e.file, n, e.from)
				}
				mutated[e.file] = strings.Replace(src, e.from, e.to, 1)
			}
			tmp := t.TempDir()
			for file, src := range mutated {
				out := filepath.Join(tmp, file)
				if err := os.WriteFile(out, []byte(src), 0o600); err != nil {
					t.Fatal(err)
				}
				replace[filepath.Join(dir, file)] = out
			}
			overlay, err := json.Marshal(map[string]any{"Replace": replace})
			if err != nil {
				t.Fatal(err)
			}
			ov := filepath.Join(tmp, "overlay.json")
			if err := os.WriteFile(ov, overlay, 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(gobin, "test", "-count=1", "-overlay", ov, "-run", "^("+strings.Join(m.caughtBy, "|")+")$", ".")
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("mutant survived: %s\n%s", m.name, out)
			}
			if strings.Contains(string(out), "[build failed]") || strings.Contains(string(out), "[setup failed]") {
				t.Fatalf("mutant %q does not build:\n%s", m.name, out)
			}
			for _, name := range m.caughtBy {
				if !regexp.MustCompile(`--- FAIL: ` + name + `\b`).Match(out) {
					t.Errorf("mutant %q: %s did not fail", m.name, name)
				}
			}
			// The red log: the first failure each mutant caused.
			for _, line := range strings.Split(string(out), "\n") {
				if strings.Contains(line, "_test.go:") && !strings.Contains(line, "pending as expected") {
					t.Logf("caught: %s", strings.TrimSpace(line))
					break
				}
			}
		})
	}
}
