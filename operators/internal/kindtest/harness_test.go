// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

// Package kindtest runs the guards of the cell operator that need real controllers against a
// kind cell (infra/tests/kind/operator-apply/install.sh): cert-manager, External Secrets,
// Traefik with two replicas, the Argo Rollouts controller, which runs AnalysisRuns, and KEDA.
//
// The test process serves the operator's webhooks to the cell's API server, registered as the
// operator registers them, and writes as the operator's user by impersonation. Each run is
// an operator of its own name (loop-runtime-operator-<run ID>), and the barrier fences the
// requests of its writer only, so a mutant run started by the mutation controls never meets
// the webhooks of the run that started it.
//
// The operator holds what production grants it and nothing more: each run binds its user to the
// operator's roles of the cell delivery chart (install.sh applies them), as the chart binds
// them to the operator's ServiceAccount. The record, the webhooks' reads, the verifier, the
// retirement and every Writer run as that user. The namespace
// exclusion webhook guards this run's environment namespaces, as it guards a cell's.
package kindtest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/exclusion"
	"github.com/getloopscale/loop-runtime/operators/internal/issuance"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

const (
	platformNamespace = "loop-runtime-system"
	// certManagerUser is the user cert-manager's controller writes as in the cell.
	certManagerUser = "system:serviceaccount:cert-manager:cert-manager"
	// externalSecretsUser is the user the External Secrets controller writes as in the cell.
	externalSecretsUser = "system:serviceaccount:external-secrets:external-secrets"
	// autoscalerUser is the user the HPA controller writes /scale as (kube-controller-manager
	// with --use-service-account-credentials, kubeadm's default).
	autoscalerUser   = "system:serviceaccount:kube-system:horizontal-pod-autoscaler"
	kedaOperatorUser = "system:serviceaccount:keda:keda-operator"
	// runLabel marks the namespaces of one run: the registrations that fence or hold
	// cert-manager select them, so a run never acts on another run's namespaces.
	runLabel = "kindtest.runtime.getloopscale.com/run"
)

var (
	scheme      = runtime.NewScheme()
	adminCfg    *rest.Config
	operatorCfg *rest.Config
	admin       client.Client
	// adminDyn is the administrator's dynamic client, for what a test sets up or checks.
	adminDyn dynamic.Interface
	// operatorAPI, dyn and disc are the operator's clients: they hold the production RBAC only.
	// auditLog is the barrier's file audit source on the API server's log (KIND_AUDIT_LOG).
	auditLog    barrier.AuditLog
	operatorAPI client.Client
	dyn         dynamic.Interface
	disc        discovery.DiscoveryInterface
	runID       string
	// operatorName is the user this run's operator writes as.
	operatorName string
	holds        = &holdPoint{}
	// secretHolds holds a write of cert-manager to a Secret after admission (the barrier saw
	// it); earlyHolds holds one before admission, in a mutating webhook.
	secretHolds = &holdPoint{}
	// earlyHolds is a mutating webhook: it marks the request it held, so that the barrier's
	// answer to that very request can be told from its answers to other writes.
	earlyHolds = &holdPoint{mark: true}
	// decisions are the barrier's answers to the writes of cert-manager.
	decisions = &decisionLog{}
	// controllerAnswers are the barrier's answers to the writes of External Secrets.
	controllerAnswers = &answerLog{user: externalSecretsUser}
	// scaleHolds holds a write of /scale by the HPA controller after the guard admitted it.
	scaleHolds = &holdPoint{}
	// kedaScaleHolds holds a write of /scale by KEDA's operator, which scales a workload below
	// the minimum of its ScaledObject up to it without the HPA.
	kedaScaleHolds = &holdPoint{}
	// producerHolds holds a CREATE of a workload controller (a Pod, ReplicaSet, EndpointSlice
	// or HorizontalPodAutoscaler) in this run's namespaces after admission.
	producerHolds = &holdPoint{}
	// scaleRefusals are the guard's refusals.
	scaleRefusals = &refusalLog{}
	// scaleGuard is the name of the configuration that registers the guard, and guardHooks
	// its webhooks.
	scaleGuard string
	guardHooks []admissionregistrationv1.ValidatingWebhook
	// exclusiveIssuer is the name of this run's admission policy (package issuance).
	exclusiveIssuer string
)

func TestMain(m *testing.M) {
	code, err := run(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(code)
}

func run(m *testing.M) (int, error) {
	if os.Getenv("KIND_NODE") == "" {
		return 0, errors.New("KIND_NODE must name the kind node container (install.sh <cluster> makes <cluster>-control-plane)")
	}
	auditPath := os.Getenv("KIND_AUDIT_LOG")
	if auditPath == "" {
		return 0, errors.New("KIND_AUDIT_LOG must name the API server's audit log as the runner sees it (install.sh shares /tmp/loop-runtime-kind-audit)")
	}
	if f, err := os.Open(auditPath); err != nil {
		return 0, fmt.Errorf("the audit log the barrier reads: %w", err)
	} else {
		f.Close()
	}
	auditLog = barrier.ScannedAuditLog{Source: barrier.AuditFile{Path: auditPath}}
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return 0, err
	}
	// The release sequence tests run releaseapply's reconciler, which reads releases typed.
	if err := loopruntimev1.AddToScheme(scheme); err != nil {
		return 0, err
	}
	cfg, err := config.GetConfig()
	if err != nil {
		return 0, fmt.Errorf("kubeconfig of the kind cell: %w", err)
	}
	adminCfg = cfg
	if admin, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return 0, err
	}
	if adminDyn, err = dynamic.NewForConfig(cfg); err != nil {
		return 0, err
	}
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return 0, err
	}
	runID = hex.EncodeToString(b)
	operatorName = "loop-runtime-operator-" + runID
	// The operator is its own user: the barrier fences its requests and no one else's. It
	// is in no group but the authenticated users', so it holds only the roles bound to it.
	operatorCfg = rest.CopyConfig(cfg)
	operatorCfg.Impersonate = rest.ImpersonationConfig{UserName: operatorName, Groups: []string{"system:authenticated"}}
	operatorCfg.Timeout = 60 * time.Second
	barrier.SendAuditIDs(operatorCfg)
	if operatorAPI, err = client.New(operatorCfg, client.Options{Scheme: scheme}); err != nil {
		return 0, err
	}
	if dyn, err = dynamic.NewForConfig(operatorCfg); err != nil {
		return 0, err
	}
	if disc, err = discovery.NewDiscoveryClientForConfig(operatorCfg); err != nil {
		return 0, err
	}

	ctx := context.Background()
	err = admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: platformNamespace}})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return 0, err
	}
	unbind, err := bindOperator(ctx)
	if err != nil {
		return 0, err
	}
	defer unbind()
	stop, err := startWebhooks(ctx)
	if err != nil {
		return 0, err
	}
	defer stop()
	return m.Run(), nil
}

// The roles of the cell delivery chart the operator holds (install.sh applies them).
const (
	operatorRole        = "loop-runtime-delivery-operator"
	operatorRecordRole  = "loop-runtime-delivery-operator-record"
	operatorRoutersRole = "loop-runtime-delivery-operator-routers"
	operatorListingRole = "loop-runtime-delivery-operator-inventory"
	routersNamespace    = "traefik"
)

// operatorSubject is this run's operator as a subject of a binding.
func operatorSubject() []rbacv1.Subject {
	return []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: operatorName}}
}

// bindOperator binds this run's operator to the operator's roles of the cell delivery chart,
// as the chart binds them to the operator's ServiceAccount. A role the cell lacks fails the
// run: the operator would hold less than production grants.
func bindOperator(ctx context.Context) (func(), error) {
	for _, role := range []client.Object{
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: operatorRole}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: operatorListingRole}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: platformNamespace, Name: operatorRecordRole}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: routersNamespace, Name: operatorRoutersRole}},
	} {
		if err := admin.Get(ctx, client.ObjectKeyFromObject(role), role); err != nil {
			return nil, fmt.Errorf("the cell delivery role %s (install.sh applies the chart's RBAC): %w", role.GetName(), err)
		}
	}
	name := "kindtest-operator-" + runID
	bindings := []client.Object{
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name},
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: operatorRole}, Subjects: operatorSubject()},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: platformNamespace, Name: name},
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: operatorRecordRole}, Subjects: operatorSubject()},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: routersNamespace, Name: name},
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: operatorRoutersRole}, Subjects: operatorSubject()},
	}
	var created []client.Object
	unbind := func() {
		for _, b := range created {
			_ = admin.Delete(context.Background(), b)
		}
	}
	for _, b := range bindings {
		if err := admin.Create(ctx, b); err != nil {
			unbind()
			return nil, fmt.Errorf("bind the operator: %w", err)
		}
		created = append(created, b)
	}
	return unbind, nil
}

// systemUsers are the users the exclusion webhook lets create in this run's environment
// namespaces besides the operator and cert-manager: the kube-controller-manager controllers that
// populate every namespace or derive the workloads' objects (kubeadm runs each under its own
// ServiceAccount), the users of the Argo Rollouts and KEDA controllers as their Deployments
// run them, and the administrator of the kind cell, which writes in this suite what the
// platform's other controllers write in a cell (the namespaces' scaffolding, the
// NetworkPolicies) and the fixtures of the tests.
//
// The derived producers are not fenced by the barrier here: issue #1176 tracks fencing them.
func systemUsers(ctx context.Context) ([]string, error) {
	users := []string{}
	for _, controller := range []string{
		"root-ca-cert-publisher", "service-account-controller", "deployment-controller",
		"replicaset-controller", "job-controller", "endpointslice-controller", "endpoint-controller",
		"endpointslicemirroring-controller",
	} {
		users = append(users, "system:serviceaccount:kube-system:"+controller)
	}
	for _, d := range []client.ObjectKey{{Namespace: "argo-rollouts", Name: "argo-rollouts"}, {Namespace: "keda", Name: "keda-operator"}} {
		dep := &appsv1.Deployment{}
		if err := admin.Get(ctx, d, dep); err != nil {
			return nil, fmt.Errorf("the controller %s: %w", d, err)
		}
		sa := dep.Spec.Template.Spec.ServiceAccountName
		if sa == "" {
			return nil, fmt.Errorf("the controller %s names no ServiceAccount", d)
		}
		users = append(users, "system:serviceaccount:"+d.Namespace+":"+sa)
	}
	kube, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		return nil, err
	}
	self, err := kube.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("the administrator's user: %w", err)
	}
	return append(users, self.Status.UserInfo.Username), nil
}

// kindGateway is the IPv4 address of this host on the kind docker network: the API server
// in the node container reaches the webhooks there.
func kindGateway() (string, error) {
	out, err := exec.Command("docker", "network", "inspect", "kind",
		"--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}").Output()
	if err != nil {
		return "", fmt.Errorf("docker network inspect kind: %w", err)
	}
	for _, gw := range strings.Fields(string(out)) {
		if ip := net.ParseIP(gw); ip != nil && ip.To4() != nil {
			return gw, nil
		}
	}
	return "", fmt.Errorf("the kind network has no IPv4 gateway: %q", out)
}

// startWebhooks serves the barrier and the hold points, and registers them with this run's
// exclusive issuer policy: the barrier exactly as barrier.Webhooks registers it for the
// operator; cert-manager and External Secrets as fenced controllers in this run's namespaces; the hold point for
// this run's CREATEs of AnalysisRuns and the one for cert-manager's Secret writes, which a
// test holds before they are stored, and the early hold point, which holds a Secret write of
// cert-manager before admission. The API server calls validating webhooks in parallel, so a
// write held by a validating hold point is already on record if the barrier admitted it.
// fencedControllers are the controllers that write in the environments' namespaces on their
// behalf: the barrier fences them, and the namespace exclusion lets them write as it lets the
// operator. A cell gives both webhooks this one list.
var fencedControllers = []string{certManagerUser, externalSecretsUser}

func startWebhooks(ctx context.Context) (func(), error) {
	ip, err := kindGateway()
	if err != nil {
		return nil, err
	}
	pair, caPEM, err := selfSigned(ip)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		return nil, err
	}
	handler, err := barrier.Handler(barrier.WebhookConfig{
		Writer:      operatorName,
		Controllers: fencedControllers,
		Record:      &barrier.Store{Client: operatorAPI, Namespace: platformNamespace, Exempt: barrier.ExemptNamespaces(platformNamespace), Admissible: roots.Admissible},
		Evidence:    &barrier.Store{Client: operatorAPI, Namespace: platformNamespace, Exempt: barrier.ExemptNamespaces(platformNamespace)},
		Environment: environmentOf,
		References:  routes.References,
	})
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/barrier", decisions.record(controllerAnswers.record(handler)))
	mux.HandleFunc("/hold", holds.serve)
	mux.HandleFunc("/hold-secret", secretHolds.serve)
	mux.HandleFunc("/hold-early", earlyHolds.serve)
	guard, err := scalebounds.Admission{Reader: operatorAPI}.Handler()
	if err != nil {
		return nil, err
	}
	mux.Handle("/scale-guard", scaleRefusals.record(guard))
	system, err := systemUsers(ctx)
	if err != nil {
		return nil, err
	}
	exclusive, err := exclusion.Admission{Operator: operatorName, System: system, Controllers: fencedControllers}.Handler()
	if err != nil {
		return nil, err
	}
	mux.Handle("/exclusive", exclusive)
	mux.HandleFunc("/hold-scale", scaleHolds.serve)
	mux.HandleFunc("/hold-keda-scale", kedaScaleHolds.serve)
	mux.HandleFunc("/hold-producer", producerHolds.serve)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}}
	go func() { _ = srv.ServeTLS(ln, "", "") }()

	url := func(path string) admissionregistrationv1.WebhookClientConfig {
		u := fmt.Sprintf("https://%s%s", ln.Addr(), path)
		return admissionregistrationv1.WebhookClientConfig{URL: &u, CABundle: caPEM}
	}
	hooks := barrier.Webhooks(url("/barrier"), []string{operatorName}, platformNamespace)
	fail, none, timeout := admissionregistrationv1.Fail, admissionregistrationv1.SideEffectClassNone, int32(30)
	namespaced := admissionregistrationv1.NamespacedScope
	thisRun := &metav1.LabelSelector{MatchLabels: map[string]string{runLabel: runID}}
	certManager := []admissionregistrationv1.MatchCondition{{Name: "cert-manager", Expression: fmt.Sprintf("request.userInfo.username == %q", certManagerUser)}}
	// The holds take cert-manager's CREATEs of Secrets: a renewal starts with the Secret of
	// the next private key, which names the Certificate as owner.
	secretWrites := []admissionregistrationv1.RuleWithOperations{{
		Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
		Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"secrets"}, Scope: &namespaced},
	}}
	// cert-manager and External Secrets are fenced by production's registration, in a
	// configuration of its own narrowed to this run's namespaces: one left behind by a run that
	// died fails closed for that run's namespaces only.
	controllers := barrier.ControllerWebhook(url("/barrier"), fencedControllers)
	controllers.NamespaceSelector.MatchLabels = map[string]string{runLabel: runID}
	fenced := []admissionregistrationv1.ValidatingWebhook{controllers}
	hooks = append(hooks, admissionregistrationv1.ValidatingWebhook{
		Name: "hold-secret.kindtest.runtime.getloopscale.com", ClientConfig: url("/hold-secret"),
		Rules: secretWrites, NamespaceSelector: thisRun, MatchConditions: certManager,
		FailurePolicy: &fail, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	})
	hooks = append(hooks, admissionregistrationv1.ValidatingWebhook{
		Name: "hold.kindtest.runtime.getloopscale.com", ClientConfig: url("/hold"),
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{"argoproj.io"}, APIVersions: []string{"*"}, Resources: []string{"analysisruns"}, Scope: &namespaced},
		}},
		MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "operator", Expression: fmt.Sprintf("request.userInfo.username == %q", operatorName)}},
		FailurePolicy:   &fail, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	})
	// The HPA controller's writes of /scale in this run's namespaces, which a test holds after
	// the guard admitted them.
	hooks = append(hooks, admissionregistrationv1.ValidatingWebhook{
		Name: "hold-scale.kindtest.runtime.getloopscale.com", ClientConfig: url("/hold-scale"),
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{"apps"}, APIVersions: []string{"*"}, Resources: []string{"deployments/scale"}, Scope: &namespaced},
		}},
		NamespaceSelector: thisRun,
		MatchConditions:   []admissionregistrationv1.MatchCondition{{Name: "autoscaler", Expression: fmt.Sprintf("request.userInfo.username == %q", autoscalerUser)}},
		FailurePolicy:     &fail, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	})
	// KEDA's operator's writes of /scale in this run's namespaces, which a test holds the same way.
	hooks = append(hooks, admissionregistrationv1.ValidatingWebhook{
		Name: "hold-keda-scale.kindtest.runtime.getloopscale.com", ClientConfig: url("/hold-keda-scale"),
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{"apps"}, APIVersions: []string{"*"}, Resources: []string{"deployments/scale"}, Scope: &namespaced},
		}},
		NamespaceSelector: thisRun,
		MatchConditions:   []admissionregistrationv1.MatchCondition{{Name: "keda", Expression: fmt.Sprintf("request.userInfo.username == %q", kedaOperatorUser)}},
		FailurePolicy:     &fail, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	})
	// The workload controllers' CREATEs of what they derive, which a test holds past the
	// deletion of the root or of the namespace. A hold that runs out lets the write go on.
	ignore := admissionregistrationv1.Ignore
	hooks = append(hooks, admissionregistrationv1.ValidatingWebhook{
		Name: "hold-producer.kindtest.runtime.getloopscale.com", ClientConfig: url("/hold-producer"),
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			Rule: admissionregistrationv1.Rule{APIGroups: []string{"", "apps", "discovery.k8s.io", "autoscaling"}, APIVersions: []string{"*"},
				Resources: []string{"pods", "replicasets", "endpointslices", "horizontalpodautoscalers"}, Scope: &namespaced},
		}},
		NamespaceSelector: thisRun,
		MatchConditions:   []admissionregistrationv1.MatchCondition{{Name: "controller", Expression: "request.userInfo.username.startsWith('system:serviceaccount:')"}},
		FailurePolicy:     &ignore, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	})
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "kindtest-" + runID}, Webhooks: hooks,
	}
	// The guard, registered as production registers it.
	// The guard, registered as production registers it, narrowed to this run's namespaces: a
	// mutant's run, in a process of its own, meets its own guard and not this one.
	scaleGuard = "kindtest-scale-guard-" + runID
	guardHooks = scalebounds.Webhooks(url("/scale-guard"))
	for i := range guardHooks {
		guardHooks[i].NamespaceSelector.MatchLabels = map[string]string{runLabel: runID}
	}
	guardCfg := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: scaleGuard}, Webhooks: guardHooks,
	}
	cmCfg := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "kindtest-cert-manager-" + runID}, Webhooks: fenced,
	}
	// The namespace exclusion, registered as production registers it, narrowed to this run's
	// namespaces: one left behind by a run that died fails closed for that run's only.
	exclusiveHooks := exclusion.Webhooks(url("/exclusive"))
	for i := range exclusiveHooks {
		for _, sel := range []*metav1.LabelSelector{exclusiveHooks[i].NamespaceSelector, exclusiveHooks[i].ObjectSelector} {
			if sel != nil {
				sel.MatchLabels = map[string]string{runLabel: runID}
			}
		}
	}
	exclusiveCfg := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "kindtest-exclusive-" + runID}, Webhooks: exclusiveHooks,
	}
	never := admissionregistrationv1.NeverReinvocationPolicy
	early := &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "kindtest-hold-" + runID},
		Webhooks: []admissionregistrationv1.MutatingWebhook{{
			Name: "hold-early.kindtest.runtime.getloopscale.com", ClientConfig: url("/hold-early"),
			Rules: secretWrites, NamespaceSelector: thisRun, MatchConditions: certManager,
			// A hold that runs out lets the write go on, as it would without the hold.
			FailurePolicy: &ignore, SideEffects: &none, TimeoutSeconds: &timeout, ReinvocationPolicy: &never,
			AdmissionReviewVersions: []string{"v1"},
		}},
	}
	exclusiveIssuer = "kindtest-exclusive-issuer-" + runID
	policy, binding := issuance.ExclusiveIssuer(exclusiveIssuer, thisRun)
	var created []client.Object
	stop := func() {
		for i := len(created) - 1; i >= 0; i-- {
			_ = admin.Delete(context.Background(), created[i])
		}
		_ = srv.Close()
	}
	for _, obj := range []client.Object{cfg, cmCfg, exclusiveCfg, early, guardCfg, policy, binding} {
		if err := admin.Create(ctx, obj); err != nil {
			stop()
			return nil, fmt.Errorf("register %s: %w", obj.GetName(), err)
		}
		created = append(created, obj)
	}
	if err := probe(ctx); err != nil {
		stop()
		return nil, err
	}
	if err := probePolicy(ctx); err != nil {
		stop()
		return nil, err
	}
	if err := probeExclusion(ctx); err != nil {
		stop()
		return nil, err
	}
	return stop, nil
}

// probe waits until the API server sends the operator's writes to the barrier: a CREATE
// without an attempt in its field manager is refused by it. The probe is a Service, an object
// the operator's role lets it create.
func probe(ctx context.Context) error {
	env := "probe-" + runID
	ns, err := namespace(ctx, "probe", env)
	if err != nil {
		return err
	}
	// No record is opened: the barrier refuses a write without an attempt before it reads
	// one, and the record is the operator's write that TestEveryOperatorWriteReachesTheBarrier
	// checks the barrier lets through.
	op, err := client.New(operatorCfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	deadline := time.Now().Add(2 * time.Minute)
	for i := 0; ; i++ {
		err := op.Create(ctx, probeService(ns, fmt.Sprintf("probe-%d", i)))
		if apierrors.IsForbidden(err) && strings.Contains(err.Error(), barrier.WebhookName) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the barrier webhook refused no write without an attempt within two minutes (last answer: %v)", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func probeService(ns, name string) *corev1.Service {
	return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "http", Port: 80}}}}
}

// probeExclusion waits until the API server sends the CREATEs in this run's environment
// namespaces to the exclusion webhook: one by a user it does not list, who holds every right
// RBAC can grant, is refused by it.
func probeExclusion(ctx context.Context) error {
	ns := "probe-" + runID
	cfg := rest.CopyConfig(adminCfg)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: "kindtest-intruder-" + runID, Groups: []string{"system:masters"}}
	intruder, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	deadline := time.Now().Add(2 * time.Minute)
	for i := 0; ; i++ {
		err := intruder.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: fmt.Sprintf("intruder-%d", i)}})
		if apierrors.IsForbidden(err) && strings.Contains(err.Error(), exclusion.WebhookName) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the exclusion webhook refused no foreign CREATE within two minutes (last answer: %v)", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// probePolicy waits until the API server enforces this run's exclusive issuer policy: a
// Certificate naming another Secret is refused, in a dry run.
func probePolicy(ctx context.Context) error {
	ns := "probe-" + runID
	deadline := time.Now().Add(2 * time.Minute)
	for {
		err := admin.Create(ctx, certificate(ns, "probe", "another-secret"), client.DryRunAll)
		if apierrors.IsInvalid(err) && strings.Contains(err.Error(), exclusiveIssuer) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the exclusive issuer policy refused no Certificate within two minutes (last answer: %v)", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// repeatedNames counts the names made under each kind and prefix in this process.
var repeatedNames = struct {
	sync.Mutex
	n map[string]int
}{n: map[string]int{}}

// repeatedName is prefix-<run ID> the first time this process names a kind of object with
// prefix, and prefix-<n>-<run ID> the n-th time, so a test run again by go test -count makes
// objects of its own (#1408). Namespaces and environments count apart, so a test's n-th
// environment and n-th namespace share their name. The name still ends with the run ID, which
// tells this run's objects apart.
func repeatedName(kind, prefix string) string {
	repeatedNames.Lock()
	defer repeatedNames.Unlock()
	repeatedNames.n[kind+"/"+prefix]++
	if n := repeatedNames.n[kind+"/"+prefix]; n > 1 {
		return fmt.Sprintf("%s-%d-%s", prefix, n, runID)
	}
	return prefix + "-" + runID
}

// namespaceName names a namespace with repeatedName.
func namespaceName(prefix string) string { return repeatedName("namespace", prefix) }

// environmentName names an environment with repeatedName.
func environmentName(prefix string) string { return repeatedName("environment", prefix) }

// environmentOf maps a namespace to its environment, the value of its environment label.
func environmentOf(ctx context.Context, ns string) (string, bool, error) {
	n := &corev1.Namespace{}
	if err := operatorAPI.Get(ctx, client.ObjectKey{Name: ns}, n); err != nil {
		return "", false, err
	}
	env, ok := n.Labels[barrier.EnvironmentLabel]
	// The environments of another run are that run's to fence.
	_, named := runEnvironments.Load(env)
	return env, ok && (strings.HasSuffix(env, "-"+runID) || named), nil
}

// runEnvironments are this run's environments whose names do not carry the run ID: those
// releaseapply names by their environment UID (releaseapply.Environment).
var runEnvironments sync.Map

// namespace creates the namespace namespaceName(prefix), of environment env unless env is empty. A
// namespace of an environment is held, as the operator holds it before its first write
// (barrier.Writer.Hold): the hold is what lets the operator list the namespace. Here the
// administrator makes it, since the environment's record is not open yet;
// TestAnalysisRunNeverOutlivesDeletion has the operator make its own.
func namespace(ctx context.Context, prefix, env string) (string, error) {
	name, err := unheldNamespace(ctx, prefix, env)
	if err != nil || env == "" {
		return name, err
	}
	hold := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: name, Name: barrier.HoldName, Finalizers: []string{barrier.HoldFinalizer}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: barrier.InventoryRole},
		Subjects:   operatorSubject(),
	}
	if err := admin.Create(ctx, hold); err != nil {
		return "", fmt.Errorf("hold namespace %s: %w", name, err)
	}
	return name, nil
}

// unheldNamespace creates the namespace namespaceName(prefix), of environment env unless env is
// empty, without a hold.
func unheldNamespace(ctx context.Context, prefix, env string) (string, error) {
	name := namespaceName(prefix)
	n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{runLabel: runID}}}
	if env != "" {
		n.Labels[barrier.EnvironmentLabel] = env
	}
	if err := admin.Create(ctx, n); err != nil {
		return "", fmt.Errorf("namespace %s: %w", name, err)
	}
	return name, nil
}

func writes() *barrier.Store {
	return &barrier.Store{Client: operatorAPI, Namespace: platformNamespace, Exempt: barrier.ExemptNamespaces(platformNamespace)}
}

func operatorClient(t *testing.T) client.Client {
	t.Helper()
	c, err := client.New(operatorCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func verifier() *barrier.Verifier {
	return &barrier.Verifier{Client: operatorAPI, Discovery: disc, Dynamic: dyn}
}

// holdPoint holds the requests it is sent until the test releases them.
type holdPoint struct {
	// mark, for a mutating hold point, annotates the held request's object with heldMarker.
	mark      bool
	mu        sync.Mutex
	namespace string
	held      chan struct{}
	release   chan struct{}
	// answered closes once the hold point has written its answer to the request it held.
	answered chan struct{}
	request  heldRequest
	// key is the writeKey of the request held last, and retry its retryKey.
	key, retry string
}

// heldMarker is the annotation a mutating hold point sets on the object of the request it
// held, to the request's UID.
const heldMarker = "kindtest.runtime.getloopscale.com/held"

// heldRequest is what a held request writes.
type heldRequest struct {
	Operation string
	Name      string
	// UID is the object's UID, set when the request was held after the API server gave it one
	// (a validating hold point).
	UID    types.UID
	Owners []metav1.OwnerReference
	// Marker is the value of heldMarker on the object, for a mutating hold point.
	Marker string
}

// heldKey is the writeKey and the retryKey of the request the hold point held last.
func (h *holdPoint) heldKey() (key, retry string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.key, h.retry
}

// writeKey names a write of /scale in the reviews of every webhook it is sent to: the API
// server gives each webhook call a request UID of its own.
func writeKey(req *admissionv1.AdmissionRequest) string {
	_, rv := scaleWrite(req)
	return retryKey(req) + " from " + rv
}

// retryKey names a write of /scale without the resourceVersion it was read at: the HPA's
// retry of a write has the retryKey of the write.
func retryKey(req *admissionv1.AdmissionRequest) string {
	replicas, _ := scaleWrite(req)
	dryRun := ""
	if req.DryRun != nil && *req.DryRun {
		dryRun = "dry-run "
	}
	return fmt.Sprintf("%s%s/%s %s/%s to %d", dryRun, req.UserInfo.Username, req.SubResource, req.Namespace, req.Name, replicas)
}

// scaleWrite reads the replicas a write of /scale asks for and the resourceVersion it read.
func scaleWrite(req *admissionv1.AdmissionRequest) (replicas int32, resourceVersion string) {
	var scale struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
		Spec     struct {
			Replicas int32 `json:"replicas"`
		} `json:"spec"`
	}
	old := scale
	_ = json.Unmarshal(req.Object.Raw, &scale)
	_ = json.Unmarshal(req.OldObject.Raw, &old)
	return scale.Spec.Replicas, old.Metadata.ResourceVersion
}

// arm makes the next request in namespace (any namespace if empty) wait; held closes when it
// arrives, and release lets it go. Requests in other namespaces pass.
func (h *holdPoint) arm(namespace string) (held <-chan struct{}, release func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.namespace, h.held, h.release, h.request = namespace, make(chan struct{}), make(chan struct{}), heldRequest{}
	h.answered = make(chan struct{})
	r := h.release
	var once sync.Once
	return h.held, func() { once.Do(func() { close(r) }) }
}

// heldAnswered closes once the hold point has answered the request it held since the last arm:
// from then on the API server has the answer, and the write goes on to storage.
func (h *holdPoint) heldAnswered() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.answered
}

// last is the request the hold point held last.
func (h *holdPoint) last() heldRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.request
}

func (h *holdPoint) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	review, err := readReview(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var full admissionv1.AdmissionReview
	_ = json.Unmarshal(body, &full)
	h.mu.Lock()
	held, release, answered := h.held, h.release, h.answered
	if held != nil && (h.namespace == "" || h.namespace == review.Request.Namespace) {
		h.held, h.release = nil, nil
		if full.Request != nil {
			h.key, h.retry = writeKey(full.Request), retryKey(full.Request)
		}
		meta := review.Request.Object.Metadata
		h.request = heldRequest{Operation: review.Request.Operation, Name: meta.Name, UID: meta.UID, Owners: meta.OwnerReferences}
		if h.mark {
			h.request.Marker = review.Request.UID
		}
	} else {
		held = nil
	}
	mark := h.mark && held != nil
	h.mu.Unlock()
	if held != nil {
		close(held)
		<-release
	}
	resp := map[string]any{"uid": review.Request.UID, "allowed": true}
	if mark {
		var patch []map[string]any
		if review.Request.Object.Metadata.Annotations == nil {
			patch = []map[string]any{{"op": "add", "path": "/metadata/annotations", "value": map[string]string{heldMarker: review.Request.UID}}}
		} else {
			patch = []map[string]any{{"op": "add", "path": "/metadata/annotations/" + strings.ReplaceAll(heldMarker, "/", "~1"), "value": review.Request.UID}}
		}
		raw, err := json.Marshal(patch)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		resp["patchType"], resp["patch"] = "JSONPatch", raw
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": review.APIVersion, "kind": review.Kind, "response": resp})
	if held != nil {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(answered)
	}
}

type review struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Request    struct {
		UID       string `json:"uid"`
		Namespace string `json:"namespace"`
		Operation string `json:"operation"`
		Object    struct {
			Metadata metav1.ObjectMeta `json:"metadata"`
		} `json:"object"`
	} `json:"request"`
}

func readReview(r *http.Request) (review, error) {
	var rv review
	err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&rv)
	return rv, err
}

// decision is the barrier's answer to one write of cert-manager.
type decision struct {
	Allowed   bool
	Message   string
	Operation string
	Name      string
	Owners    []metav1.OwnerReference
}

// decisionLog hands the barrier's answer to the next write of cert-manager in a namespace that
// names an owner to the test that waits for it.
type decisionLog struct {
	mu      sync.Mutex
	marker  string
	decided chan decision
}

// expect returns a channel that receives the barrier's answer to the request a mutating hold
// point marked with marker.
func (d *decisionLog) expect(marker string) <-chan decision {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.marker, d.decided = marker, make(chan decision, 1)
	return d.decided
}

// record serves the barrier through next and keeps its answers to cert-manager.
func (d *decisionLog) record(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())

		var req admissionv1.AdmissionReview
		var resp admissionv1.AdmissionReview
		if json.Unmarshal(body, &req) != nil || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || req.Request == nil || resp.Response == nil {
			return
		}
		var obj struct {
			Metadata metav1.ObjectMeta `json:"metadata"`
		}
		_ = json.Unmarshal(req.Request.Object.Raw, &obj)
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.decided == nil || d.marker == "" || obj.Metadata.Annotations[heldMarker] != d.marker {
			return
		}
		out := decision{Allowed: resp.Response.Allowed, Operation: string(req.Request.Operation), Name: obj.Metadata.Name, Owners: obj.Metadata.OwnerReferences}
		if resp.Response.Result != nil {
			out.Message = resp.Response.Result.Message
		}
		d.decided <- out
		d.decided = nil
	})
}

// answerLog keeps the barrier's answers to the writes of one user.
type answerLog struct {
	user    string
	mu      sync.Mutex
	answers []answer
}

// answer is the barrier's answer to one write.
type answer struct {
	Allowed                    bool
	Message                    string
	Operation, Namespace, Name string
}

// count is the number of answers kept so far.
func (l *answerLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.answers)
}

// refusedSince returns the barrier's last refusal of a write of the object namespace/name
// among the answers kept after the first n.
func (l *answerLog) refusedSince(n int, namespace, name string) (answer, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.answers) - 1; i >= n; i-- {
		if a := l.answers[i]; !a.Allowed && a.Namespace == namespace && a.Name == name {
			return a, true
		}
	}
	return answer{}, false
}

// record serves the barrier through next and keeps its answers to the user.
func (l *answerLog) record(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		var req, resp admissionv1.AdmissionReview
		if json.Unmarshal(body, &req) == nil && json.Unmarshal(rec.Body.Bytes(), &resp) == nil &&
			req.Request != nil && resp.Response != nil && req.Request.UserInfo.Username == l.user {
			var obj struct {
				Metadata metav1.ObjectMeta `json:"metadata"`
			}
			_ = json.Unmarshal(req.Request.Object.Raw, &obj)
			a := answer{Allowed: resp.Response.Allowed, Operation: string(req.Request.Operation), Namespace: req.Request.Namespace, Name: obj.Metadata.Name}
			if resp.Response.Result != nil {
				a.Message = resp.Response.Result.Message
			}
			l.mu.Lock()
			l.answers = append(l.answers, a)
			l.mu.Unlock()
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
}

func selfSigned(ip string) (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "kindtest"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(3 * time.Hour),
		IPAddresses: []net.IP{net.ParseIP(ip)}, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	pair, err := tls.X509KeyPair(certPEM, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	return pair, certPEM, err
}

// scaleRefusal is one write the guard answered, refused unless Allowed.
type scaleRefusal struct {
	Namespace, User, Message, Key, Retry string
	Allowed                              bool
}

// refusalLog keeps the guard's answers, in order.
type refusalLog struct {
	mu      sync.Mutex
	refused []scaleRefusal
	// answers are the guard's answers by writeKey.
	answers map[string]bool
}

// answer is the guard's answer to the write named key, and whether it gave one.
func (l *refusalLog) answer(key string) (allowed, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	allowed, ok = l.answers[key]
	return allowed, ok
}

// count is the number of answers kept so far.
func (l *refusalLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.refused)
}

// since returns the answers kept after the first n.
func (l *refusalLog) since(n int) []scaleRefusal {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]scaleRefusal(nil), l.refused[n:]...)
}

// record serves the guard through next and keeps its refusals.
func (l *refusalLog) record(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		// The answer is kept before the API server receives it: a write stored after an
		// admission is always found in the log.
		l.keep(body, rec.Body.Bytes())
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
}

// keep records the guard's answer in response to the review in request.
func (l *refusalLog) keep(request, response []byte) {
	var req, resp admissionv1.AdmissionReview
	if json.Unmarshal(request, &req) != nil || json.Unmarshal(response, &resp) != nil || req.Request == nil || resp.Response == nil {
		return
	}
	out := scaleRefusal{Namespace: req.Request.Namespace, User: req.Request.UserInfo.Username, Key: writeKey(req.Request), Retry: retryKey(req.Request), Allowed: resp.Response.Allowed}
	if resp.Response.Result != nil {
		out.Message = resp.Response.Result.Message
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.answers == nil {
		l.answers = map[string]bool{}
	}
	l.answers[out.Key] = out.Allowed
	l.refused = append(l.refused, out)
}
