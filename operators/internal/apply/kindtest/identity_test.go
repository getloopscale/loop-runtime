// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"fmt"
	"strings"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/apply"
)

// serviceAccountConfig gives the tests a second identity, as in a cell: a ServiceAccount of
// the platform namespace, bound to cluster-admin, authenticated by a token the API server
// issues for it. It returns the client configuration and the username the API server sees.
func serviceAccountConfig(ctx context.Context, c client.Client, base *rest.Config, name string) (*rest.Config, string, error) {
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: platformNamespace, Name: name}}
	if err := c.Create(ctx, sa); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, "", fmt.Errorf("service account %s: %w", name, err)
	}
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "kindtest-" + name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: platformNamespace, Name: name}},
	}
	if err := c.Create(ctx, binding); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, "", fmt.Errorf("cluster role binding of %s: %w", name, err)
	}
	token := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: ptr.To(int64(4 * 3600))}}
	if err := c.SubResource("token").Create(ctx, sa, token); err != nil {
		return nil, "", fmt.Errorf("token of %s: %w", name, err)
	}
	cfg := rest.AnonymousClientConfig(base)
	cfg.BearerToken = token.Status.Token
	cfg.QPS, cfg.Burst, cfg.Timeout = base.QPS, base.Burst, base.Timeout
	apply.SendAuditIDs(cfg)
	sc, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, "", err
	}
	review := &authenticationv1.SelfSubjectReview{}
	if err := sc.Create(ctx, review); err != nil {
		return nil, "", fmt.Errorf("who %s is: %w", name, err)
	}
	want := "system:serviceaccount:" + platformNamespace + ":" + name
	if got := review.Status.UserInfo.Username; got != want {
		return nil, "", fmt.Errorf("the token of %s authenticates as %q, want %q", name, got, want)
	}
	return cfg, want, nil
}

// protectJournals installs the policy that keeps the journals out of reach of every writer
// but the ones named: a ValidatingAdmissionPolicy on the ConfigMaps journal-* of the platform
// namespace, bound with the Deny action. It waits until an update by another user is refused.
func protectJournals(ctx context.Context, c client.Client, writers []string) (func(), error) {
	quoted := make([]string, len(writers))
	for i, w := range writers {
		quoted[i] = "'" + w + "'"
	}
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "loop-runtime-journal-writers"},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptr.To(admissionregistrationv1.Fail),
			MatchConstraints: &admissionregistrationv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": platformNamespace}},
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update, admissionregistrationv1.Delete},
						Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"}},
					},
				}},
			},
			Validations: []admissionregistrationv1.Validation{{
				Expression: fmt.Sprintf("!(object != null ? object : oldObject).metadata.name.startsWith('journal-') || request.userInfo.username in [%s]", strings.Join(quoted, ", ")),
				Message:    "only the operator and its create-uid webhook write the journals",
			}},
		},
	}
	if err := c.Create(ctx, policy); err != nil {
		return nil, fmt.Errorf("journal policy: %w", err)
	}
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: policy.Name},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        policy.Name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
	if err := c.Create(ctx, binding); err != nil {
		_ = c.Delete(ctx, policy)
		return nil, fmt.Errorf("journal policy binding: %w", err)
	}
	stop := func() {
		_ = c.Delete(context.Background(), binding)
		_ = c.Delete(context.Background(), policy)
	}
	// The API server picks the policy up asynchronously: wait until a journal CREATE by
	// another user is refused.
	deadline := time.Now().Add(2 * time.Minute)
	for i := 0; ; i++ {
		probe := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: platformNamespace, Name: fmt.Sprintf("journal-policy-probe-%d", i)}}
		err := c.Create(ctx, probe)
		if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) {
			return stop, nil
		}
		if err != nil {
			stop()
			return nil, fmt.Errorf("journal policy probe: %w", err)
		}
		_ = c.Delete(ctx, probe)
		if time.Now().After(deadline) {
			stop()
			return nil, fmt.Errorf("the journal policy refused nothing within two minutes")
		}
		time.Sleep(time.Second)
	}
}
