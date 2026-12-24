// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// API RBAC: on the deployed core cluster, the loop-runtime-api ServiceAccount holds none of
// the grants #1374 removed (Secrets and ConfigMaps in every namespace, every platform CR in
// every namespace) and still holds the Secret its ArgoCD token provider reads. The journey
// asks the API server with SubjectAccessReviews, as the host's own identity, so it reads
// the RBAC that is live, not the chart that was rendered.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=api-rbac
package dogfood

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// apiRBACContext is the kubectl context of the core cluster in both environments that
	// run this journey (CLUSTER_CONTEXTS in infra/validate/environments).
	apiRBACContext = "core"
	apiRBACUser    = "system:serviceaccount:loop-runtime-system:loop-runtime-api"
)

// apiAccess is one question for the authorizer about the API's ServiceAccount.
type apiAccess struct {
	namespace, group, resource, name, verb string
}

func (a apiAccess) String() string {
	where := "every namespace"
	if a.namespace != "" {
		where = "namespace " + a.namespace
	}
	what := a.resource
	if a.group != "" {
		what += "." + a.group
	}
	if a.name != "" {
		what += "/" + a.name
	}
	return fmt.Sprintf("%s %s in %s", a.verb, what, where)
}

// allowed asks the core API server whether the API's ServiceAccount may do a.
func (a apiAccess) allowed(ctx context.Context) (bool, error) {
	review := map[string]any{
		"apiVersion": "authorization.k8s.io/v1",
		"kind":       "SubjectAccessReview",
		"spec": map[string]any{
			"user":   apiRBACUser,
			"groups": []string{"system:serviceaccounts", "system:serviceaccounts:loop-runtime-system", "system:authenticated"},
			"resourceAttributes": map[string]string{
				"namespace": a.namespace, "group": a.group, "resource": a.resource, "name": a.name, "verb": a.verb,
			},
		},
	}
	body, err := json.Marshal(review)
	if err != nil {
		return false, err
	}
	out, err := kubectlStdin(ctx, string(body), "--context", apiRBACContext, "create", "-f", "-", "-o", "jsonpath={.status.allowed}")
	if err != nil {
		return false, fmt.Errorf("SubjectAccessReview for %s: %w: %s", a, err, strings.TrimSpace(out))
	}
	// kubectlStdin returns stderr too: a warning next to the answer must not read as a denial.
	switch answer := strings.TrimSpace(out); answer {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("SubjectAccessReview for %s: want true or false, got %q", a, answer)
	}
}

var _ = Describe("API RBAC", Label("live", "dogfood", "api-rbac"), Ordered, func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Minute)
		DeferCleanup(func() { cancel() })
	})

	It("grants the API no Secret, ConfigMap or platform CR outside its namespace, and keeps what it uses", func() {
		denied := []apiAccess{
			{verb: "list", resource: "secrets"},
			{verb: "get", resource: "secrets", namespace: "argocd"},
			{verb: "list", resource: "secrets", namespace: "argocd"},
			{verb: "get", resource: "secrets", namespace: "kube-system"},
			{verb: "list", resource: "secrets", namespace: "loop-runtime-system"},
			{verb: "watch", resource: "secrets", namespace: "loop-runtime-system"},
			{verb: "list", resource: "configmaps"},
			{verb: "get", resource: "configmaps", namespace: "loop-runtime-system"},
			{verb: "list", resource: "tenants", group: "runtime.getloopscale.com"},
			{verb: "get", resource: "platformbootstraps", group: "runtime.getloopscale.com", namespace: "loop-runtime-system"},
			{verb: "get", resource: "clustercredentials", group: "runtime.getloopscale.com", namespace: "loop-runtime-system"},
			// #1402: no Secret of the namespace but the two named ones, and no create.
			{verb: "create", resource: "secrets", namespace: "loop-runtime-system"},
			{verb: "get", resource: "secrets", namespace: "loop-runtime-system", name: "secret-tn-a-web-api-key"},
			{verb: "update", resource: "secrets", namespace: "loop-runtime-system", name: "secret-tn-a-web-api-key"},
			{verb: "delete", resource: "secrets", namespace: "loop-runtime-system", name: "secret-tn-a-web-api-key"},
		}
		var granted []string
		for _, a := range denied {
			ok, err := a.allowed(ctx)
			Expect(err).ToNot(HaveOccurred())
			if ok {
				granted = append(granted, a.String())
			}
		}
		Expect(granted).To(BeEmpty(), "the API ServiceAccount still holds grants #1374 and #1402 removed")

		kept := []apiAccess{
			{verb: "get", resource: "secrets", namespace: "loop-runtime-system", name: "argocd-refresh-credentials"},
			{verb: "get", resource: "secrets", namespace: "loop-runtime-system", name: "loop-runtime-api-tokens"},
			{verb: "update", resource: "secrets", namespace: "loop-runtime-system", name: "loop-runtime-api-tokens"},
			{verb: "patch", resource: "tenants", group: "runtime.getloopscale.com", namespace: "loop-runtime-system"},
			{verb: "list", resource: "clustercredentials", group: "runtime.getloopscale.com", namespace: "loop-runtime-system"},
		}
		var missing []string
		for _, a := range kept {
			ok, err := a.allowed(ctx)
			Expect(err).ToNot(HaveOccurred())
			if !ok {
				missing = append(missing, a.String())
			}
		}
		Expect(missing).To(BeEmpty(), "the API ServiceAccount lost a grant its code uses on core")
	})
})
