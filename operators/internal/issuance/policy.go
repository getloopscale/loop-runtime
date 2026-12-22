// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package issuance keeps every Certificate of an environment writing a Secret of its own.
//
// cert-manager writes the Secret a Certificate names in spec.secretName. Two Certificates
// naming the same Secret overwrite each other's: cert-manager checks for such duplicates only
// before it triggers an issuance (pkg/controller/certificates/trigger in v1.21), from its
// caches, and an issuance requested on the Certificate itself (a forced renewal) writes the
// Secret without that check. The admission policy of this package refuses, at the API server,
// any Certificate whose secretName is not its own name: object names are unique in a
// namespace, so no two Certificates of an environment can name one Secret, and the check
// reads nothing but the object it admits.
package issuance

import (
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ExclusiveIssuer is the ValidatingAdmissionPolicy that refuses a Certificate whose Secret is
// not named after it, and its binding, which denies in the namespaces namespaces selects (the
// environments' namespaces, by their environment label).
func ExclusiveIssuer(name string, namespaces *metav1.LabelSelector) (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	fail := admissionregistrationv1.Fail
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &fail,
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
						Rule: admissionregistrationv1.Rule{
							APIGroups: []string{"cert-manager.io"}, APIVersions: []string{"*"}, Resources: []string{"certificates"},
						},
					},
				}},
			},
			Validations: []admissionregistrationv1.Validation{{
				Expression: "object.spec.secretName == object.metadata.name",
				Message:    "a Certificate of an environment writes the Secret named after it: spec.secretName must equal metadata.name",
			}},
		},
	}
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
			MatchResources:    &admissionregistrationv1.MatchResources{NamespaceSelector: namespaces},
		},
	}
	return policy, binding
}
