// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package vapdeleteguardrail

import (
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/qtestutil"
)

// stubRender returns a canned render so the hermetic tests never need the helm binary
// (crdsemanticdiff HelmRenderOverride precedent).
func stubRender(body string) Renderer {
	return func(string, []string) (string, error) { return body, nil }
}

const goodRender = `
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: loop-runtime-protect-platform-deletes
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: ["argoproj.io"]
        operations: ["DELETE"]
        resources: ["applications", "appprojects"]
      - apiGroups: ["runtime.getloopscale.com"]
        operations: ["DELETE"]
        resources: ["tenants", "environments", "clustercredentials"]
      - apiGroups: ["postgresql.cnpg.io"]
        operations: ["DELETE"]
        resources: ["clusters", "databases", "poolers", "backups", "scheduledbackups"]
      - apiGroups: ["barmancloud.cnpg.io"]
        operations: ["DELETE"]
        resources: ["objectstores"]
      - apiGroups: ["apiextensions.k8s.io"]
        operations: ["DELETE"]
        resources: ["customresourcedefinitions"]
  matchConditions:
    - name: skip-cluster-internal-gc
      expression: >-
        request.userInfo.username != 'system:serviceaccount:kube-system:namespace-controller'
        && request.userInfo.username != 'system:kube-controller-manager'
        && !('system:masters' in request.userInfo.groups)
    - name: skip-platform-identities
      expression: >-
        !(request.userInfo.username in [
          'system:serviceaccount:loop-runtime-system:loop-runtime-tenant-operator',
          'system:serviceaccount:loop-runtime-system:loop-runtime-api'
        ])
  validations:
    - expression: 'false'
`

// --- EC-1: the CRD itself must be guarded -----------------------------------------
//
// This is the vector of the reference incident: deleting the CRD garbage-collects every
// instance, so a policy that guards only instances leaves the actual attack path open.

func TestGuardrail_FailsWhenCRDRuleMissing(t *testing.T) {
	noCRD := strings.ReplaceAll(goodRender, "customresourcedefinitions", "somethingelse")
	rep := Report{}
	rep.checkRenderedPolicy(noCRD)
	if rep.OK() {
		t.Fatal("expected failure when customresourcedefinitions is not guarded (EC-1)")
	}
}

// A deleted CloudNativePG Cluster takes its volumes with it: the data resources are
// guarded like the ones that hold deployments.
func TestGuardrail_FailsWhenTheDataResourcesAreNotGuarded(t *testing.T) {
	noData := strings.ReplaceAll(goodRender, "postgresql.cnpg.io", "example.io")
	rep := Report{}
	rep.checkRenderedPolicy(noData)
	if rep.OK() {
		t.Fatal("expected failure when the CloudNativePG resources are not guarded")
	}
}

// --- EC-2: an empty exemption list silently inverts the policy ---------------------

func TestGuardrail_FailsWhenExemptListShorterThanTwo(t *testing.T) {
	oneIdentity := strings.Replace(goodRender,
		"'system:serviceaccount:loop-runtime-system:loop-runtime-api'\n", "", 1)
	rep := Report{}
	rep.checkExemptions(oneIdentity)
	if rep.OK() {
		t.Fatal("expected failure with fewer than 2 platform exemptions (EC-2): " +
			"`!(x in [])` is always true, so the policy would deny every delete")
	}
}

func TestGuardrail_PassesWithTwoExemptions(t *testing.T) {
	rep := Report{}
	rep.checkExemptions(goodRender)
	if !rep.OK() {
		t.Fatalf("expected pass with 2 exemptions + GC exemptions, got %+v", rep.Findings)
	}
}

// --- B33: the cluster GC must stay exempt -----------------------------------------

func TestGuardrail_FailsWhenGCExemptionMissing(t *testing.T) {
	noGC := strings.ReplaceAll(goodRender,
		"system:serviceaccount:kube-system:namespace-controller", "system:someone-else")
	rep := Report{}
	rep.checkExemptions(noGC)
	if rep.OK() {
		t.Fatal("expected failure when the namespace-controller is not exempt (B33)")
	}
}

// kubeSystemPrefixRender is the shape the admission-policies helper
// (loop-runtime-admission.systemActorExemptions) renders: every kube-system service account
// is exempt by prefix, which covers the namespace-controller without naming it.
const kubeSystemPrefixRender = `
  matchConditions:
    - name: exclude-system-actors
      expression: >-
        !(request.userInfo.username.startsWith('system:serviceaccount:kube-system:'))
        && request.userInfo.username != 'system:kube-controller-manager'
        && !(request.userInfo.username in [
          'system:serviceaccount:loop-runtime-system:loop-runtime-api',
          'system:serviceaccount:loop-runtime-system:loop-runtime-tenant-operator'
        ])
        && !('system:masters' in request.userInfo.groups)
`

func TestGuardrail_AcceptsKubeSystemPrefixAsNamespaceControllerExemption(t *testing.T) {
	rep := Report{}
	rep.checkExemptions(kubeSystemPrefixRender)
	if !rep.OK() {
		t.Fatalf("a kube-system prefix exemption covers the namespace-controller (B33), got %+v", rep.Findings)
	}
}

func TestGuardrail_FailsWhenKubeSystemPrefixIsNotAnExemption(t *testing.T) {
	// The prefix appearing somewhere else (a message, an unrelated rule) is not an
	// exemption: only the negated startsWith form keeps the GC out of the policy.
	notExempt := strings.Replace(kubeSystemPrefixRender,
		"!(request.userInfo.username.startsWith('system:serviceaccount:kube-system:'))",
		"request.userInfo.username.startsWith('system:serviceaccount:kube-system:')", 1)
	rep := Report{}
	rep.checkExemptions(notExempt)
	if rep.OK() {
		t.Fatal("expected failure: a positive startsWith does not exempt the namespace-controller (B33)")
	}
}

// --- EC-7: on DELETE the CEL must read oldObject, not object -----------------------

func TestGuardrail_FailsWhenExpressionUsesObjectOnDelete(t *testing.T) {
	bad := goodRender + "\n    - expression: 'object.metadata.name != \"x\"'\n"
	rep := Report{}
	rep.checkNoObjectRefUnderDelete(bad)
	if rep.OK() {
		t.Fatal("expected failure when an expression references object. on a DELETE rule (EC-7)")
	}
}

func TestGuardrail_AllowsOldObjectOnDelete(t *testing.T) {
	ok := goodRender + "\n    - expression: 'oldObject.metadata.name != \"x\"'\n"
	rep := Report{}
	rep.checkNoObjectRefUnderDelete(ok)
	if !rep.OK() {
		t.Fatalf("oldObject must be accepted on DELETE, got %+v", rep.Findings)
	}
}

// --- EC-3: the gate must parse RENDERED output, never the raw templated file -------
//
// The template's first line is `{{- if .Values… }}` and the helmfile is .gotmpl; a raw
// YAML parse fails on both. This asserts the gate goes through a Renderer.

func TestGuardrail_RendersViaHelmNotRawYAML(t *testing.T) {
	root := qtestutil.Root(t)
	called := false
	render := func(dir string, vals []string) (string, error) {
		called = true
		return goodRender, nil
	}
	_ = Check(root, render)
	if !called {
		t.Fatal("gate did not go through the Renderer — parsing the raw template would " +
			"fail on the leading `{{- if }}` (EC-3)")
	}
}

// --- Repo-state checks: these are the RED tests for T1.1/T1.2/T1.4 -----------------

func TestGuardrail_TemplateExistsInChart(t *testing.T) {
	root := qtestutil.Root(t)
	rep := Report{}
	rep.checkTemplatePresent(root)
	if !rep.OK() {
		t.Fatalf("T1.1 not implemented: %+v", rep.Findings)
	}
}

func TestGuardrail_ToggleDefaultsOff(t *testing.T) {
	root := qtestutil.Root(t)
	rep := Report{}
	rep.checkToggleDefaultOff(root)
	if !rep.OK() {
		t.Fatalf("toggle must exist and default to false in the chart: %+v", rep.Findings)
	}
}

func TestGuardrail_InstalledOnMgmt(t *testing.T) {
	root := qtestutil.Root(t)
	rep := Report{}
	rep.checkInstalledOnMgmt(root)
	if !rep.OK() {
		t.Fatalf("T1.2 not implemented — the policy would run on no cluster: %+v", rep.Findings)
	}
}

// End-to-end against the real repo with a stubbed renderer.
func TestGuardrail_FullCheckAgainstRepo(t *testing.T) {
	root := qtestutil.Root(t)
	rep := Check(root, stubRender(goodRender))
	if !rep.OK() {
		t.Fatalf("gate failing against repo state: %+v", rep.Findings)
	}
}

// --- EC-7 is decided per policy, by the operations it matches (#1924) ----------------

// createUpdatePolicy reads object freely: it never sees a DELETE.
const createUpdatePolicy = `
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: writes-only
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: [""]
        operations: ["CREATE", "UPDATE"]
        resources: ["serviceaccounts"]
  matchConditions:
    - name: labelled
      expression: "has(object.metadata.labels)"
  validations:
    - expression: "object.metadata.name == 'app'"
`

func TestGuardrail_IgnoresObjectInAPolicyThatMatchesNoDelete(t *testing.T) {
	rep := Report{}
	rep.checkNoObjectRefUnderDelete(goodRender + createUpdatePolicy)
	if !rep.OK() {
		t.Fatalf("a CREATE/UPDATE-only policy never evaluates a DELETE, got %+v", rep.Findings)
	}
}

// deletePolicy matches DELETE and reads object behind request.operation, directly and
// through a variable, in single- and multi-line expressions.
const deletePolicy = `
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: release-like
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: ["runtime.getloopscale.com"]
        operations: ["CREATE", "UPDATE", "DELETE"]
        resources: ["environmentreleases"]
  variables:
    - name: release
      expression: "request.operation == 'DELETE' ? oldObject : object"
    - name: changed
      expression: >-
        request.operation == 'UPDATE' &&
        object.spec != oldObject.spec
    - name: size
      expression: >-
        request.operation == 'DELETE' ? 0 :
        size(object.metadata.labels)
  validations:
    - expression: "!variables.changed || object.spec.epoch > 0"
    - expression: "!variables.changed || variables.size <= 10"
`

func TestGuardrail_AcceptsObjectGuardedByTheOperation(t *testing.T) {
	rep := Report{}
	rep.checkNoObjectRefUnderDelete(goodRender + deletePolicy)
	if !rep.OK() {
		t.Fatalf("reads of object behind request.operation are safe on a DELETE, got %+v", rep.Findings)
	}
}

// TestGuardrail_FailsOnAnUnguardedVariableOverMultipleLines is the metadataBytes case of the
// release policy: a multi-line variable that reads object, guarded only by the rule that
// reads it. The line scan this replaced did not see it.
func TestGuardrail_FailsOnAnUnguardedVariableOverMultipleLines(t *testing.T) {
	unguarded := strings.Replace(deletePolicy, "request.operation == 'DELETE' ? 0 :\n        size(", "size(", 1)
	if unguarded == deletePolicy {
		t.Fatal("the fixture edit did not apply")
	}
	rep := Report{}
	rep.checkNoObjectRefUnderDelete(goodRender + unguarded)
	if rep.OK() {
		t.Fatal("a multi-line variable that reads object with no guard must fail on a DELETE policy")
	}
	if !strings.Contains(rep.Findings[0].Message, "release-like") || !strings.Contains(rep.Findings[0].Message, "variables[size]") {
		t.Fatalf("the finding must name the policy and the variable, got %q", rep.Findings[0].Message)
	}
}

// TestGuardrail_AMessageInheritsItsValidationsGuard: a messageExpression runs only when its
// validation fails, so a guarded validation guards its message too.
func TestGuardrail_AMessageInheritsItsValidationsGuard(t *testing.T) {
	withMessage := strings.Replace(deletePolicy,
		"    - expression: \"!variables.changed || object.spec.epoch > 0\"\n",
		"    - expression: \"!variables.changed || object.spec.epoch > 0\"\n      messageExpression: \"'epoch ' + string(object.spec.epoch)\"\n", 1)
	if withMessage == deletePolicy {
		t.Fatal("the fixture edit did not apply")
	}
	rep := Report{}
	rep.checkNoObjectRefUnderDelete(goodRender + withMessage)
	if !rep.OK() {
		t.Fatalf("the message of a guarded validation is guarded, got %+v", rep.Findings)
	}
}

// TestGuardrail_IgnoresAPolicyThatRefusesEveryDelete: the leader generation policy refuses
// every DELETE by its first validation, so what its other validations read on a DELETE
// changes nothing.
func TestGuardrail_IgnoresAPolicyThatRefusesEveryDelete(t *testing.T) {
	refusing := strings.Replace(createUpdatePolicy, `operations: ["CREATE", "UPDATE"]`, `operations: ["CREATE", "UPDATE", "DELETE"]`, 1)
	refusing = strings.Replace(refusing, "  validations:\n", "  validations:\n    - expression: \"request.operation != 'DELETE'\"\n", 1)
	rep := Report{}
	rep.checkNoObjectRefUnderDelete(goodRender + refusing)
	if !rep.OK() {
		t.Fatalf("a policy that refuses every DELETE is decided before object is read, got %+v", rep.Findings)
	}
	// Without that validation the same policy reads object on every DELETE it admits.
	admitting := strings.Replace(createUpdatePolicy, `operations: ["CREATE", "UPDATE"]`, `operations: ["CREATE", "UPDATE", "DELETE"]`, 1)
	rep = Report{}
	rep.checkNoObjectRefUnderDelete(goodRender + admitting)
	if rep.OK() {
		t.Fatal("the policy without its refusal of DELETE must fail")
	}
}
