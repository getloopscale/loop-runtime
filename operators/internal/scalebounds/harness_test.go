// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalebounds_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// The tests run against a real API server and etcd (envtest, the versions the
// operator-admission job of .github/workflows/ci.yml installs). No controller runs: the tests
// play KEDA and the HPA controller, through their own users. The guard is served by the test
// process, and so is a hold point that keeps an autoscaler's write of /scale between its
// admission and its storage.

const (
	platformNamespace = "loop-runtime-system"
	operatorName      = "loop-runtime-operator"
	autoscalerName    = "system:serviceaccount:kube-system:horizontal-pod-autoscaler"
	kedaName          = "system:serviceaccount:keda:keda-operator"
	intruderName      = "someone-else"
	registration      = "scalebounds-test"
)

var (
	scheme      = runtime.NewScheme()
	admin       client.Client
	autoscaler  client.Client
	keda        client.Client
	intruder    client.Client
	operatorCfg *rest.Config
	dyn         dynamic.Interface
	namespaceSq atomic.Int64
	holds       = &holdPoint{}
	// createHolds holds an intruder's CREATE of a Deployment after the guard admitted it.
	createHolds = &holdPoint{}
	// fenceHolds holds the operator's update of a Deployment (the certifying write), after
	// the guard admitted it and before it is stored.
	fenceHolds = &holdPoint{}
	// guardHooks are the guard's webhooks as this run registers them.
	guardHooks []admissionregistrationv1.ValidatingWebhook
	// answers are the guard's answers, by writeKey.
	answers = &answerLog{answers: map[string]bool{}, sent: map[string]int{}}
)

// restoreLabel marks a namespace where a mutating webhook turns the operator's updates of
// Deployments into no-ops: it restores the stored labels, annotations and managed fields.
const restoreLabel = "scalebounds.test/restore"

// denyLabel marks a namespace where another webhook refuses every write of /scale with a
// message that names the guard; stripLabel one where a mutating webhook drops the pause from
// a ScaledObject created there.
const (
	denyLabel  = "scalebounds.test/deny"
	stripLabel = "scalebounds.test/strip-pause"
	// raiseLabel marks a namespace where a mutating webhook raises every Deployment created
	// there to 3 replicas.
	raiseLabel = "scalebounds.test/raise"
	// keepLabel marks a namespace where a mutating webhook keeps the stored replicas and
	// resourceVersion in the operator's updates of Deployments, so a stale update applies to
	// whatever the Deployment has become.
	keepLabel = "scalebounds.test/keep"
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
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return 0, errors.New("KUBEBUILDER_ASSETS is not set: install the envtest binaries with setup-envtest (see the operator-admission job in .github/workflows/ci.yml)")
	}
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return 0, err
	}
	env := &envtest.Environment{CRDs: []*apiextensionsv1.CustomResourceDefinition{scaledObjectCRD()}}
	cfg, err := envtestguard.Start(env)
	if err != nil {
		return 0, fmt.Errorf("start envtest: %w", err)
	}
	defer func() { _ = env.Stop() }()
	if admin, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return 0, err
	}
	if dyn, err = dynamic.NewForConfig(cfg); err != nil {
		return 0, err
	}
	for _, u := range []struct {
		name string
		c    *client.Client
		cfg  **rest.Config
	}{{operatorName, nil, &operatorCfg}, {autoscalerName, &autoscaler, nil}, {kedaName, &keda, nil}, {intruderName, &intruder, nil}} {
		user, err := env.AddUser(envtest.User{Name: u.name, Groups: []string{"system:masters"}}, cfg)
		if err != nil {
			return 0, fmt.Errorf("user %s: %w", u.name, err)
		}
		if u.cfg != nil {
			*u.cfg = user.Config()
			barrier.SendAuditIDs(*u.cfg)
		}
		if u.c != nil {
			if *u.c, err = client.New(user.Config(), client.Options{Scheme: scheme}); err != nil {
				return 0, err
			}
		}
	}
	ctx := context.Background()
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: platformNamespace}}); err != nil {
		return 0, err
	}
	stop, err := startWebhooks(ctx)
	if err != nil {
		return 0, err
	}
	defer stop()
	return m.Run(), nil
}

// scaledObjectCRD serves keda.sh/v1alpha1 ScaledObjects with a status subresource, and no
// schema: the tests only need the object the guard reads.
func scaledObjectCRD() *apiextensionsv1.CustomResourceDefinition {
	preserve := true
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "scaledobjects.keda.sh"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "keda.sh", Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "scaledobjects", Singular: "scaledobject", Kind: "ScaledObject", ListKind: "ScaledObjectList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1alpha1", Served: true, Storage: true,
				Schema:       &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &preserve}},
				Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
			}},
		},
	}
}

// startWebhooks serves the guard as Webhooks registers it, and the hold point for the
// autoscaler's writes of /scale, then waits until the API server sends both their requests.
func startWebhooks(ctx context.Context) (func(), error) {
	pair, caPEM, err := selfSigned("127.0.0.1")
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	reader, err := client.New(rest.CopyConfig(operatorCfg), client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}
	guard, err := scalebounds.Admission{Reader: reader}.Handler()
	if err != nil {
		return nil, err
	}
	var sawGuard atomic.Bool
	mux := http.NewServeMux()
	served := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawGuard.Store(true)
		answers.record(guard).ServeHTTP(w, r)
	})
	// The guard also answers under /guard/, the address of a registration the tests move.
	mux.Handle("/guard", served)
	mux.Handle("/guard/", served)
	mux.HandleFunc("/hold", holds.serve)
	mux.HandleFunc("/restore", restore)
	mux.HandleFunc("/hold-create", createHolds.serve)
	mux.HandleFunc("/hold-fence", fenceHolds.serve)
	mux.HandleFunc("/deny", denyNamingTheGuard)
	mux.HandleFunc("/strip-pause", stripPause)
	mux.HandleFunc("/raise", raiseReplicas)
	mux.HandleFunc("/keep", keepStored)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	url := func(path string) admissionregistrationv1.WebhookClientConfig {
		u := fmt.Sprintf("https://%s%s", ln.Addr(), path)
		return admissionregistrationv1.WebhookClientConfig{URL: &u, CABundle: caPEM}
	}
	fail, none, timeout := admissionregistrationv1.Fail, admissionregistrationv1.SideEffectClassNone, int32(30)
	namespaced := admissionregistrationv1.NamespacedScope
	hold := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "scalebounds-test-hold"},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{{
			Name: "hold.scalebounds.test", ClientConfig: url("/hold"),
			Rules: []admissionregistrationv1.RuleWithOperations{{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
				Rule:       admissionregistrationv1.Rule{APIGroups: []string{"apps"}, APIVersions: []string{"*"}, Resources: []string{"deployments/scale"}, Scope: &namespaced},
			}},
			MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "autoscaler", Expression: fmt.Sprintf("request.userInfo.username == %q", autoscalerName)}},
			FailurePolicy:   &fail, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
		}},
	}
	guardHooks = scalebounds.Webhooks(url("/guard"))
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: registration}, Webhooks: guardHooks,
	}
	never := admissionregistrationv1.NeverReinvocationPolicy
	restoring := &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "scalebounds-test-restore"},
		Webhooks: []admissionregistrationv1.MutatingWebhook{{
			Name: "restore.scalebounds.test", ClientConfig: url("/restore"),
			Rules: []admissionregistrationv1.RuleWithOperations{{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
				Rule:       admissionregistrationv1.Rule{APIGroups: []string{"apps"}, APIVersions: []string{"*"}, Resources: []string{"deployments"}, Scope: &namespaced},
			}},
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{restoreLabel: "true"}},
			MatchConditions:   []admissionregistrationv1.MatchCondition{{Name: "operator", Expression: fmt.Sprintf("request.userInfo.username == %q", operatorName)}},
			FailurePolicy:     &fail, SideEffects: &none, TimeoutSeconds: &timeout, ReinvocationPolicy: &never, AdmissionReviewVersions: []string{"v1"},
		}},
	}
	hold.Webhooks = append(hold.Webhooks, admissionregistrationv1.ValidatingWebhook{
		Name: "hold-create.scalebounds.test", ClientConfig: url("/hold-create"),
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{"apps"}, APIVersions: []string{"*"}, Resources: []string{"deployments"}, Scope: &namespaced},
		}},
		MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "intruder", Expression: fmt.Sprintf("request.userInfo.username == %q", intruderName)}},
		FailurePolicy:   &fail, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	}, admissionregistrationv1.ValidatingWebhook{
		Name: "hold-fence.scalebounds.test", ClientConfig: url("/hold-fence"),
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{"apps"}, APIVersions: []string{"*"}, Resources: []string{"deployments"}, Scope: &namespaced},
		}},
		MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "operator", Expression: fmt.Sprintf("request.userInfo.username == %q && !request.dryRun", operatorName)}},
		FailurePolicy:   &fail, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	}, admissionregistrationv1.ValidatingWebhook{
		// Another webhook whose refusal names the guard, in the namespaces labelled denyLabel.
		Name: "deny.scalebounds.test", ClientConfig: url("/deny"),
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{"apps"}, APIVersions: []string{"*"}, Resources: []string{"deployments/scale"}, Scope: &namespaced},
		}},
		NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: denyLabel, Operator: metav1.LabelSelectorOpExists}}},
		FailurePolicy:     &fail, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	})
	restoring.Webhooks = append(restoring.Webhooks, admissionregistrationv1.MutatingWebhook{
		// A mutating webhook that drops the pause from a ScaledObject created in the namespaces
		// labelled stripLabel.
		Name: "strip-pause.scalebounds.test", ClientConfig: url("/strip-pause"),
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{"keda.sh"}, APIVersions: []string{"*"}, Resources: []string{"scaledobjects"}, Scope: &namespaced},
		}},
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{stripLabel: "true"}},
		FailurePolicy:     &fail, SideEffects: &none, TimeoutSeconds: &timeout, ReinvocationPolicy: &never, AdmissionReviewVersions: []string{"v1"},
	}, admissionregistrationv1.MutatingWebhook{
		Name: "raise.scalebounds.test", ClientConfig: url("/raise"),
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{"apps"}, APIVersions: []string{"*"}, Resources: []string{"deployments"}, Scope: &namespaced},
		}},
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{raiseLabel: "true"}},
		FailurePolicy:     &fail, SideEffects: &none, TimeoutSeconds: &timeout, ReinvocationPolicy: &never, AdmissionReviewVersions: []string{"v1"},
	}, admissionregistrationv1.MutatingWebhook{
		Name: "keep.scalebounds.test", ClientConfig: url("/keep"),
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{"apps"}, APIVersions: []string{"*"}, Resources: []string{"deployments"}, Scope: &namespaced},
		}},
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{keepLabel: "true"}},
		MatchConditions:   []admissionregistrationv1.MatchCondition{{Name: "operator", Expression: fmt.Sprintf("request.userInfo.username == %q && !request.dryRun", operatorName)}},
		FailurePolicy:     &fail, SideEffects: &none, TimeoutSeconds: &timeout, ReinvocationPolicy: &never, AdmissionReviewVersions: []string{"v1"},
	})
	stop := func() {
		_ = admin.Delete(context.Background(), cfg)
		_ = admin.Delete(context.Background(), hold)
		_ = admin.Delete(context.Background(), restoring)
		_ = srv.Close()
	}
	// The API server serves the ScaledObject listing the guard makes before any review reaches
	// the guard. Until the watch cache of the CRD envtest just installed is up, the API server
	// answers that listing with 429 "storage is (re)initializing" and Retry-After: 1, and
	// client-go waits and asks again inside the review: every first review took about 1 s on
	// the ops runner, against 1 ms for later ones, and on a loaded runner the wait ran past the
	// registration's 10 s, which ended TestMain (#1831).
	var unserved error
	if err := wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		_, unserved = scalebounds.ScaledObjectOf(ctx, reader, platformNamespace, "probe")
		return unserved == nil, nil
	}); err != nil {
		stop()
		return nil, fmt.Errorf("the API server did not serve the guard's listing of ScaledObjects within two minutes: %w (last answer: %v)", err, unserved)
	}
	for _, obj := range []client.Object{cfg, hold, restoring} {
		if err := admin.Create(ctx, obj); err != nil {
			stop()
			return nil, fmt.Errorf("register %s: %w", obj.GetName(), err)
		}
	}
	// The probe changes the replicas of a Deployment in an environment, through the Deployment
	// and through its scale subresource, until the guard sees one of them.
	ns, err := newEnvironment(ctx, "probe")
	if err != nil {
		stop()
		return nil, err
	}
	if err := awaitGuard(time.Now().Add(2*time.Minute), 200*time.Millisecond, sawGuard.Load, func(i int32) error { return probeGuard(ctx, ns, i) }); err != nil {
		stop()
		return nil, err
	}
	return stop, nil
}

// awaitGuard runs step, with 1, 2, 3 and so on, every interval until seen reports that the API
// server called the guard, and fails once deadline passes, with the last error of a step. An
// error of a step is the guard not being ready yet, not a failure of the probe: the first review
// goes to a guard whose server and client have not served one, and on a loaded runner it can
// run out of the registration's 10 s (#1831).
func awaitGuard(deadline time.Time, interval time.Duration, seen func() bool, step func(i int32) error) error {
	var last error
	for i := int32(1); !seen(); i++ {
		if time.Now().After(deadline) {
			return fmt.Errorf("the API server did not call the guard within two minutes (last write of the probe: %v)", last)
		}
		last = step(i)
		time.Sleep(interval)
	}
	return nil
}

// probeGuard creates the probe Deployment in ns while it is not there, and otherwise changes
// its replicas to i, through the Deployment and through its scale subresource.
func probeGuard(ctx context.Context, ns string, i int32) error {
	dep := deployment(ns, "probe", i)
	if err := admin.Get(ctx, client.ObjectKeyFromObject(dep), dep); apierrors.IsNotFound(err) {
		return admin.Create(ctx, dep)
	} else if err != nil {
		return err
	}
	dep.Spec.Replicas = &i
	if err := admin.Update(ctx, dep); err != nil {
		return err
	}
	scale := &autoscalingv1.Scale{}
	if err := admin.SubResource("scale").Get(ctx, dep, scale); err != nil {
		return err
	}
	scale.Spec.Replicas = i + 100
	return admin.SubResource("scale").Update(ctx, dep, client.WithSubResourceBody(scale))
}

// newEnvironment creates the namespace of an environment, labelled as the operator labels it,
// and opens its barrier record.
func newEnvironment(ctx context.Context, prefix string) (string, error) {
	return newNamespace(ctx, prefix, map[string]string{barrier.EnvironmentLabel: ""})
}

// newNamespace creates a namespace with labels, the environment label set to its name when
// labels name it, and opens its barrier record.
func newNamespace(ctx context.Context, prefix string, labels map[string]string) (string, error) {
	name := fmt.Sprintf("%s-%d", prefix, namespaceSq.Add(1))
	set := map[string]string{}
	for k, v := range labels {
		set[k] = v
	}
	if _, ok := set[barrier.EnvironmentLabel]; ok {
		set[barrier.EnvironmentLabel] = name
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: set}}
	if err := admin.Create(ctx, ns); err != nil {
		return "", err
	}
	return name, writes().Open(ctx, name, 1, name)
}

func environment(t *testing.T, prefix string) string {
	t.Helper()
	return namespaceWith(t, prefix, map[string]string{barrier.EnvironmentLabel: ""})
}

func namespaceWith(t *testing.T, prefix string, labels map[string]string) string {
	t.Helper()
	ns, err := newNamespace(context.Background(), prefix, labels)
	if err != nil {
		t.Fatal(err)
	}
	return ns
}

func writes() *barrier.Store {
	return &barrier.Store{Client: admin, Namespace: platformNamespace, Exempt: barrier.ExemptNamespaces(platformNamespace)}
}

func writer(t *testing.T, env string) *barrier.Writer {
	t.Helper()
	c, err := client.New(operatorCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return &barrier.Writer{Client: c, Dynamic: dyn, Record: writes(), Environment: env, Generation: 1}
}

func chain(t *testing.T, env string) scalebounds.Chain {
	t.Helper()
	return scalebounds.Chain{Writer: writer(t, env), Reader: admin, Registration: registration, Guard: guardHooks}
}

func deployment(ns, name string, replicas int32) *appsv1.Deployment {
	labels := map[string]string{"app": name}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "app"}}},
			},
		},
	}
}

// scaledObject is the canonical ScaledObject of the Deployment named target.
func scaledObject(ns, target string) *unstructured.Unstructured {
	so := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"scaleTargetRef": map[string]any{"name": target}, "minReplicaCount": int64(0), "maxReplicaCount": int64(3)},
	}}
	so.SetGroupVersionKind(scalebounds.ScaledObjectGVK)
	so.SetNamespace(ns)
	so.SetName(scalebounds.ScaledObjectName(target))
	return so
}

// served creates a Deployment at replicas and its canonical ScaledObject.
func served(t *testing.T, ns, name string, replicas int32) (*appsv1.Deployment, *unstructured.Unstructured) {
	t.Helper()
	ctx := context.Background()
	dep, so := deployment(ns, name, replicas), scaledObject(ns, name)
	for _, obj := range []client.Object{dep, so} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	return dep, so
}

// reportPaused plays KEDA: it sets the Paused condition of the ScaledObject to status.
func reportPaused(t *testing.T, ns, target string, status metav1.ConditionStatus) {
	t.Helper()
	ctx := context.Background()
	so := &unstructured.Unstructured{}
	so.SetGroupVersionKind(scalebounds.ScaledObjectGVK)
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: scalebounds.ScaledObjectName(target)}, so); err != nil {
		t.Fatal(err)
	}
	conditions := []any{map[string]any{"type": "Paused", "status": string(status), "reason": "ScaledObjectPaused"}}
	if err := unstructured.SetNestedSlice(so.Object, conditions, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	if err := keda.Status().Update(ctx, so); err != nil {
		t.Fatal(err)
	}
}

// replicasOf reads the Deployment's replicas.
func replicasOf(t *testing.T, ns, name string) int32 {
	t.Helper()
	dep := &appsv1.Deployment{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, dep); err != nil {
		t.Fatal(err)
	}
	return *dep.Spec.Replicas
}

// holdPoint holds the next autoscaler write of /scale in a namespace, after the guard
// admitted it (the API server calls validating webhooks in parallel) and before it is stored.
type holdPoint struct {
	mu        sync.Mutex
	namespace string
	held      chan struct{}
	release   chan struct{}
	// key is the writeKey of the request held last.
	key string
}

// heldKey is the writeKey of the request the hold point held last.
func (h *holdPoint) heldKey() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.key
}

// writeKey names a write of /scale in the reviews of every webhook it is sent to: the API
// server gives each webhook call a request UID of its own.
func writeKey(req *admissionv1.AdmissionRequest) string {
	var scale struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
		Spec     struct {
			Replicas int32 `json:"replicas"`
		} `json:"spec"`
	}
	old := scale
	_ = json.Unmarshal(req.Object.Raw, &scale)
	_ = json.Unmarshal(req.OldObject.Raw, &old)
	dryRun := ""
	if req.DryRun != nil && *req.DryRun {
		dryRun = "dry-run "
	}
	return fmt.Sprintf("%s%s/%s %s/%s from %s to %d", dryRun, req.UserInfo.Username, req.SubResource, req.Namespace, req.Name, old.Metadata.ResourceVersion, scale.Spec.Replicas)
}

func (h *holdPoint) arm(namespace string) (held <-chan struct{}, release func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.namespace, h.held, h.release = namespace, make(chan struct{}), make(chan struct{})
	r := h.release
	var once sync.Once
	return h.held, func() { once.Do(func() { close(r) }) }
}

func (h *holdPoint) serve(w http.ResponseWriter, r *http.Request) {
	review := &admissionv1.AdmissionReview{}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err == nil {
		err = json.Unmarshal(body, review)
	}
	if err != nil || review.Request == nil {
		http.Error(w, fmt.Sprintf("decode the review: %v", err), http.StatusBadRequest)
		return
	}
	h.mu.Lock()
	held, release := h.held, h.release
	if held != nil && h.namespace == review.Request.Namespace {
		h.held, h.release, h.key = nil, nil, writeKey(review.Request)
	} else {
		held = nil
	}
	h.mu.Unlock()
	if held != nil {
		close(held)
		<-release
	}
	out := &admissionv1.AdmissionReview{TypeMeta: review.TypeMeta,
		Response: &admissionv1.AdmissionResponse{UID: review.Request.UID, Allowed: true}}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func selfSigned(ip string) (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "scalebounds-test"},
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

// admissionRequest is the guard's request for a write of /scale from before to after.
func admissionRequest(t *testing.T, before, after *autoscalingv1.Scale) *admissionv1.AdmissionRequest {
	t.Helper()
	raw := func(s *autoscalingv1.Scale) []byte {
		s.TypeMeta = metav1.TypeMeta{APIVersion: "autoscaling/v1", Kind: "Scale"}
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	return &admissionv1.AdmissionRequest{
		UID: "test", Operation: admissionv1.Update, Namespace: after.Namespace, Name: after.Name,
		Resource:    metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
		SubResource: "scale",
		OldObject:   runtime.RawExtension{Raw: raw(before)}, Object: runtime.RawExtension{Raw: raw(after)},
	}
}

// failingReader answers every read with a 503.
type failingReader struct{}

func (failingReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return apierrors.NewServiceUnavailable("the API server is unavailable")
}

func (failingReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return apierrors.NewServiceUnavailable("the API server is unavailable")
}

// answerLog keeps the guard's answers by request UID, and counts the requests it was sent by
// namespace, resource and subresource.
type answerLog struct {
	mu      sync.Mutex
	answers map[string]bool
	sent    map[string]int
}

// sentTo is how many requests the guard was sent for resource/subresource in namespace ns.
func (l *answerLog) sentTo(ns, resource, subresource string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sent[ns+"/"+resource+"/"+subresource]
}

// answer is the guard's answer to the write named key, and whether it gave one.
func (l *answerLog) answer(key string) (allowed, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	allowed, ok = l.answers[key]
	return allowed, ok
}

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
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		var req, resp admissionv1.AdmissionReview
		if json.Unmarshal(body, &req) != nil || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || req.Request == nil || resp.Response == nil {
			return
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		l.answers[writeKey(req.Request)] = resp.Response.Allowed
		l.sent[req.Request.Namespace+"/"+req.Request.Resource.Resource+"/"+req.Request.SubResource]++
	})
}

// restore answers the operator's update of a Deployment with a patch back to the stored
// annotations and managed fields, so that the update changes nothing.
func restore(w http.ResponseWriter, r *http.Request) {
	review := &admissionv1.AdmissionReview{}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err == nil {
		err = json.Unmarshal(body, review)
	}
	if err != nil || review.Request == nil {
		http.Error(w, fmt.Sprintf("decode the review: %v", err), http.StatusBadRequest)
		return
	}
	var old struct {
		Metadata struct {
			Labels        map[string]string `json:"labels"`
			Annotations   map[string]string `json:"annotations"`
			ManagedFields json.RawMessage   `json:"managedFields"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(review.Request.OldObject.Raw, &old); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	annotations := map[string]string{}
	for k, v := range old.Metadata.Annotations {
		annotations[k] = v
	}
	labels := map[string]string{}
	for k, v := range old.Metadata.Labels {
		labels[k] = v
	}
	patch := []map[string]any{
		{"op": "add", "path": "/metadata/labels", "value": labels},
		{"op": "add", "path": "/metadata/annotations", "value": annotations},
		{"op": "add", "path": "/metadata/managedFields", "value": old.Metadata.ManagedFields},
	}
	raw, err := json.Marshal(patch)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	pt := admissionv1.PatchTypeJSONPatch
	out := &admissionv1.AdmissionReview{TypeMeta: review.TypeMeta,
		Response: &admissionv1.AdmissionResponse{UID: review.Request.UID, Allowed: true, PatchType: &pt, Patch: raw}}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// notFoundReader answers every read with a 404.
type notFoundReader struct{}

func (notFoundReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return apierrors.NewNotFound(scalebounds.ScaledObjectGVK.GroupVersion().WithResource("scaledobjects").GroupResource(), "")
}

func (notFoundReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return apierrors.NewNotFound(scalebounds.ScaledObjectGVK.GroupVersion().WithResource("scaledobjects").GroupResource(), "")
}

// denyNamingTheGuard refuses the write with a message that names the guard.
func denyNamingTheGuard(w http.ResponseWriter, r *http.Request) {
	review := &admissionv1.AdmissionReview{}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(review); err != nil || review.Request == nil {
		http.Error(w, fmt.Sprintf("decode the review: %v", err), http.StatusBadRequest)
		return
	}
	out := &admissionv1.AdmissionReview{TypeMeta: review.TypeMeta, Response: &admissionv1.AdmissionResponse{
		UID: review.Request.UID, Allowed: false,
		Result: &metav1.Status{Status: metav1.StatusFailure, Code: http.StatusForbidden, Reason: metav1.StatusReasonForbidden,
			Message: denial(review.Request.Namespace)},
	}}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// stripPause removes the pause annotation from the ScaledObject being created.
func stripPause(w http.ResponseWriter, r *http.Request) {
	review := &admissionv1.AdmissionReview{}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(review); err != nil || review.Request == nil {
		http.Error(w, fmt.Sprintf("decode the review: %v", err), http.StatusBadRequest)
		return
	}
	resp := &admissionv1.AdmissionResponse{UID: review.Request.UID, Allowed: true}
	var obj struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	if json.Unmarshal(review.Request.Object.Raw, &obj) == nil {
		if _, ok := obj.Metadata.Annotations[scalebounds.PausedReplicasAnnotation]; ok {
			raw, _ := json.Marshal([]map[string]any{{"op": "remove", "path": "/metadata/annotations/" + strings.ReplaceAll(scalebounds.PausedReplicasAnnotation, "/", "~1")}})
			pt := admissionv1.PatchTypeJSONPatch
			resp.PatchType, resp.Patch = &pt, raw
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(&admissionv1.AdmissionReview{TypeMeta: review.TypeMeta, Response: resp})
}

// denial is the message of another webhook's refusal: it names the guard, or in the namespaces
// labelled denyLabel=quote quotes the refusal the API server reports for the guard.
func denial(namespace string) string {
	ns := &corev1.Namespace{}
	if err := admin.Get(context.Background(), client.ObjectKey{Name: namespace}, ns); err == nil && ns.Labels[denyLabel] == "quote" {
		return fmt.Sprintf("policy error: admission webhook %q denied the request", scalebounds.WebhookName)
	}
	return "policy requires " + scalebounds.WebhookName
}

// raiseReplicas sets the Deployment being created to 3 replicas.
func raiseReplicas(w http.ResponseWriter, r *http.Request) {
	review := &admissionv1.AdmissionReview{}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(review); err != nil || review.Request == nil {
		http.Error(w, fmt.Sprintf("decode the review: %v", err), http.StatusBadRequest)
		return
	}
	raw, _ := json.Marshal([]map[string]any{{"op": "replace", "path": "/spec/replicas", "value": 3}})
	pt := admissionv1.PatchTypeJSONPatch
	resp := &admissionv1.AdmissionResponse{UID: review.Request.UID, Allowed: true, PatchType: &pt, Patch: raw}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(&admissionv1.AdmissionReview{TypeMeta: review.TypeMeta, Response: resp})
}

// keepStored copies the stored replicas and resourceVersion into the update it reviews.
func keepStored(w http.ResponseWriter, r *http.Request) {
	review := &admissionv1.AdmissionReview{}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(review); err != nil || review.Request == nil {
		http.Error(w, fmt.Sprintf("decode the review: %v", err), http.StatusBadRequest)
		return
	}
	old := &appsv1.Deployment{}
	if err := json.Unmarshal(review.Request.OldObject.Raw, old); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	raw, err := json.Marshal([]map[string]any{
		{"op": "replace", "path": "/spec/replicas", "value": old.Spec.Replicas},
		{"op": "replace", "path": "/metadata/resourceVersion", "value": old.ResourceVersion},
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	pt := admissionv1.PatchTypeJSONPatch
	resp := &admissionv1.AdmissionResponse{UID: review.Request.UID, Allowed: true, PatchType: &pt, Patch: raw}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(&admissionv1.AdmissionReview{TypeMeta: review.TypeMeta, Response: resp})
}
