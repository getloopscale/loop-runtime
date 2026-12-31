// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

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
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
)

// The tests run the barrier against a real API server and etcd (envtest, the versions the
// operator-admission job of .github/workflows/ci.yml installs), with the API server's audit
// log on. The barrier webhook and a holding webhook are served by the test process; the API
// server calls them on every CREATE and UPDATE of a ConfigMap by the operator in a namespace
// labeled for the tests.

const (
	platformNamespace = "loop-runtime-system"
	operatorName      = "loop-runtime-operator"
	controllerName    = "system:serviceaccount:cert-manager:cert-manager"
	// systemCreatorName is the root CA publisher (barrier.SystemCreators).
	systemCreatorName = "system:serviceaccount:kube-system:root-ca-cert-publisher"
	// noEnvironmentPrefix starts the name of a test namespace that belongs to no environment.
	noEnvironmentPrefix = "noenv-"
	// unknownEnvironmentPrefix starts the name of a test namespace whose environment the
	// barrier cannot look up.
	unknownEnvironmentPrefix = "unknownenv-"
	// deadLabel marks the namespaces of a test that runs with the barrier down.
	deadLabel = "barrier-test.runtime.getloopscale.com/down"
	testLabel = "barrier.runtime.getloopscale.com/test"
)

var (
	scheme      = runtime.NewScheme()
	admin       client.Client
	adminCfg    *rest.Config
	operatorCfg *rest.Config
	// controllerCfg writes as a controller the barrier fences in environments (cert-manager
	// in a cell).
	controllerCfg *rest.Config
	// systemCfg writes as the root CA publisher, one of the SystemCreators, which creates
	// kube-root-ca.crt in every namespace with no owner.
	systemCfg *rest.Config
	auditPath string

	// records routes the barrier webhook to the record store of each environment: a test that
	// injects a fault in the webhook's own record writes installs its store here.
	records sync.Map // environment -> *barrier.Store
	// holds are the operator CREATEs the holding webhook keeps waiting, by object name.
	holds sync.Map // name -> *hold
	// faults are the answers the operator's transport takes away, by namespace.
	faults sync.Map // namespace -> faultKind
	// holdExpired names the last object whose hold ran out before its test released it.
	holdExpired atomic.Value
	// breaks are the objects whose next write the holding webhook fails at the transport,
	// after the barrier saw it, by name (breakWrite).
	breaks sync.Map // name -> struct{}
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
	if os.Getenv(childEnv) != "" {
		return runChild()
	}
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return 0, errors.New("KUBEBUILDER_ASSETS is not set: install the envtest binaries with setup-envtest (see the operator-admission job in .github/workflows/ci.yml)")
	}
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return 0, err
	}
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		return 0, err
	}
	ctx := context.Background()
	if v := os.Getenv(sharedEnv); v != "" {
		// A mutant: the API server of the process that runs the mutants, with fixtures of
		// its own (mutation_test.go).
		var spec sharedControlPlane
		if err := json.Unmarshal([]byte(v), &spec); err != nil {
			return 0, fmt.Errorf("decode %s: %w", sharedEnv, err)
		}
		if err := useControlPlane(spec); err != nil {
			return 0, err
		}
		controlPlane = spec
	} else {
		dir, err := os.MkdirTemp("", "barrier-envtest-")
		if err != nil {
			return 0, err
		}
		defer os.RemoveAll(dir)
		env, err := startControlPlane(ctx, dir)
		if err != nil {
			return 0, err
		}
		defer func() { _ = env.Stop() }()
		controlPlane = shared
	}
	if err := installWidgets(ctx); err != nil {
		return 0, err
	}
	stop, err := startWebhooks(ctx)
	if err != nil {
		return 0, err
	}
	defer stop()
	return m.Run(), nil
}

// sharedEnv carries, to each mutant's tests, the control plane of the process that runs the
// mutants (sharedControlPlane, as JSON): the mutants share one API server and keep their
// fixtures apart by fixtureID.
const sharedEnv = "BARRIER_SHARED_CONTROL_PLANE"

// sharedControlPlane is how a mutant reaches the shared API server: a kubeconfig per user,
// the API server's audit log, and the fixture ID of the mutant.
type sharedControlPlane struct {
	Admin, Operator, Controller, System string
	AuditLog                            string
	FixtureID                           string
}

// shared is the control plane this process started, for its mutants. Empty in a mutant.
var shared sharedControlPlane

// controlPlane is the control plane this process uses, started or shared: a child process
// of a test runs on it (apply_test.go).
var controlPlane sharedControlPlane

// fixtureID tells this process's fixtures apart from those of the other processes on the same
// API server: it starts the name of every namespace and cluster-scoped object a test creates,
// and is the value of testLabel. Every webhook the harness registers is narrowed to it.
var fixtureID = "t0"

func fixturePrefix() string { return fixtureID + "-" }

// fixtureName is a new name for a namespace of this process: base, a number, and the prefix.
func fixtureName(base string) string {
	return fmt.Sprintf("%s%s-%d", fixturePrefix(), base, namespaceSeq.Add(1))
}

// fixtureAgent is the User-Agent of every request of this process: the audit log tells the
// processes' writes apart by it (TestMutantsTouchNoObjectOfAnother).
func fixtureAgent(id string) string { return "barrier-fixture/" + id }

// startControlPlane starts the API server and etcd, installs what every process shares (the
// platform namespace, the widgets), and writes a kubeconfig per user into dir for the mutants.
func startControlPlane(ctx context.Context, dir string) (*envtest.Environment, error) {
	policy := filepath.Join(dir, "audit-policy.yaml")
	auditPath = filepath.Join(dir, "audit.log")
	if err := os.WriteFile(policy, []byte("apiVersion: audit.k8s.io/v1\nkind: Policy\nrules:\n- level: Metadata\n"), 0o600); err != nil {
		return nil, err
	}
	env := &envtest.Environment{}
	env.ControlPlane.GetAPIServer().Configure().
		Set("audit-policy-file", policy).
		Set("audit-log-path", auditPath).
		Set("audit-log-mode", "blocking").
		// One file for the whole run: the API server's log rotates at 100 MiB by default, and
		// fixtureCollisions reads the current file only.
		Set("audit-log-maxsize", "102400")
	cfg, err := envtestguard.Start(env)
	if err != nil {
		return nil, fmt.Errorf("start envtest: %w", err)
	}
	shared = sharedControlPlane{AuditLog: auditPath}
	users := []struct {
		name string
		path *string
	}{{"barrier-admin", &shared.Admin}, {operatorName, &shared.Operator}, {controllerName, &shared.Controller}, {systemCreatorName, &shared.System}}
	for i, u := range users {
		user, err := env.AddUser(envtest.User{Name: u.name, Groups: []string{"system:masters"}}, cfg)
		if err != nil {
			_ = env.Stop()
			return nil, fmt.Errorf("user %s: %w", u.name, err)
		}
		kc, err := user.KubeConfig()
		if err != nil {
			_ = env.Stop()
			return nil, err
		}
		*u.path = filepath.Join(dir, fmt.Sprintf("kubeconfig-%d", i))
		if err := os.WriteFile(*u.path, kc, 0o600); err != nil {
			_ = env.Stop()
			return nil, err
		}
	}
	if err := useControlPlane(shared); err != nil {
		_ = env.Stop()
		return nil, err
	}
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: platformNamespace}}); err != nil {
		_ = env.Stop()
		return nil, err
	}
	return env, nil
}

// useControlPlane builds the clients of every user from spec. A mutant takes its fixture ID
// from spec; the process that started the control plane keeps t0.
func useControlPlane(spec sharedControlPlane) error {
	if spec.FixtureID != "" {
		fixtureID = spec.FixtureID
	}
	auditPath = spec.AuditLog
	load := func(path string) (*rest.Config, error) {
		kc, err := os.ReadFile(path) //nolint:gosec // G304: a kubeconfig the parent test process wrote
		if err != nil {
			return nil, err
		}
		cfg, err := clientcmd.RESTConfigFromKubeConfig(kc)
		if err != nil {
			return nil, fmt.Errorf("kubeconfig %s: %w", path, err)
		}
		cfg.UserAgent = fixtureAgent(fixtureID)
		// As envtest sets it: a kubeconfig carries no rate, and client-go's default of 5
		// requests a second would throttle the tests.
		cfg.QPS, cfg.Burst = 1000, 2000
		return cfg, nil
	}
	var err error
	if adminCfg, err = load(spec.Admin); err != nil {
		return err
	}
	if admin, err = client.New(adminCfg, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	if operatorCfg, err = load(spec.Operator); err != nil {
		return err
	}
	operatorCfg.Timeout = 30 * time.Second
	if controllerCfg, err = load(spec.Controller); err != nil {
		return err
	}
	if systemCfg, err = load(spec.System); err != nil {
		return err
	}
	barrier.SendAuditIDs(operatorCfg)
	operatorCfg.Wrap(func(rt http.RoundTripper) http.RoundTripper { return faultTransport{next: rt} })
	return nil
}

// widgetGroup serves widgets, a custom resource in two versions: v1 (stored) and v2, and
// widgetlists, a resource of its own whose kind, WidgetList, is the name a client would make
// up for a list of widgets. The widgets' list kind is WidgetCollection. Each process on the
// shared API server has a group of its own: some tests change which versions are served.
func widgetGroup() string { return fixtureID + ".barrier.test" }

func widgetVersion(name string, storage bool) apiextensionsv1.CustomResourceDefinitionVersion {
	return apiextensionsv1.CustomResourceDefinitionVersion{Name: name, Served: true, Storage: storage,
		Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
			Type: "object", XPreserveUnknownFields: ptr.To(true)}}}
}

func installWidgets(ctx context.Context) error {
	if err := installCRD(ctx, apiextensionsv1.CustomResourceDefinitionNames{Plural: "widgets", Singular: "widget", Kind: "Widget", ListKind: "WidgetCollection"},
		widgetVersion("v1", true), widgetVersion("v2", false)); err != nil {
		return err
	}
	return installCRD(ctx, apiextensionsv1.CustomResourceDefinitionNames{Plural: "widgetlists", Singular: "widgetlist", Kind: "WidgetList", ListKind: "WidgetListList"},
		widgetVersion("v1", true))
}

func installCRD(ctx context.Context, names apiextensionsv1.CustomResourceDefinitionNames, versions ...apiextensionsv1.CustomResourceDefinitionVersion) error {
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: names.Plural + "." + widgetGroup()},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: widgetGroup(), Scope: apiextensionsv1.NamespaceScoped, Names: names, Versions: versions,
		},
	}
	// The processes that share one API server install the same definitions.
	if err := admin.Create(ctx, crd); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("%s CRD: %w", names.Plural, err)
	}
	return awaitCRD(func(c *apiextensionsv1.CustomResourceDefinition) error {
		return admin.Get(ctx, client.ObjectKeyFromObject(c), c)
	}, admin.RESTMapper(), crd, time.Minute, 200*time.Millisecond)
}

// awaitCRD returns once the definition, read by get, is Established and each of its served
// versions maps, through mapper, to its own plural. Established comes before the API server's
// discovery serves the resource, and until it does a client's mapper finds no kind and the
// client refuses a write without sending it (#1344). The mapper reads the group version from
// the API server again on every miss. A kind can also map to another resource for a while:
// client-go's discovery mapper takes Kind+"List" for the list of every resource, so WidgetList
// maps to widgets until the widgetlists resource is discovered.
func awaitCRD(get func(*apiextensionsv1.CustomResourceDefinition) error, mapper meta.RESTMapper, crd *apiextensionsv1.CustomResourceDefinition, timeout, interval time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if err := get(crd); err != nil {
			return err
		}
		ready := false
		for _, c := range crd.Status.Conditions {
			if c.Type == apiextensionsv1.Established && c.Status == apiextensionsv1.ConditionTrue {
				ready = true
			}
		}
		var unmapped error
		for _, v := range crd.Spec.Versions {
			if !ready || !v.Served {
				continue
			}
			m, err := mapper.RESTMapping(schema.GroupKind{Group: crd.Spec.Group, Kind: crd.Spec.Names.Kind}, v.Name)
			switch {
			case err != nil:
				unmapped = err
			case m.Resource.Resource != crd.Spec.Names.Plural:
				unmapped = fmt.Errorf("%s/%s %s maps to resource %s", crd.Spec.Group, v.Name, crd.Spec.Names.Kind, m.Resource.Resource)
			}
		}
		if ready && unmapped == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the %s CRD was not established and mapped within %s (established %t, mapping: %v)", crd.Spec.Names.Plural, timeout, ready, unmapped)
		}
		time.Sleep(interval)
	}
}

// barrierClient reaches the barrier's handler this process serves.
var barrierClient admissionregistrationv1.WebhookClientConfig

// operatorClient is a client authenticated as the operator.
func operatorClient(t *testing.T) client.Client {
	t.Helper()
	c, err := client.New(operatorCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// routedRecord admits on the store the environment's test installed, or on a plain one.
type routedRecord struct{ plain *barrier.Store }

func (r routedRecord) Admit(ctx context.Context, environment string, a barrier.Attempt) error {
	if s, ok := records.Load(environment); ok {
		return s.(*barrier.Store).Admit(ctx, environment, a)
	}
	return r.plain.Admit(ctx, environment, a)
}

func (r routedRecord) Get(ctx context.Context, environment string) (barrier.Record, error) {
	if s, ok := records.Load(environment); ok {
		return s.(*barrier.Store).Get(ctx, environment)
	}
	return r.plain.Get(ctx, environment)
}

// routedEvidence lets the barrier see the DELETEs of an environment, unless its test made the
// barrier blind to them, as when the deletions webhook is down.
type routedEvidence struct{ plain *barrier.Store }

// blind holds the environments whose DELETEs the barrier does not see.
var blind sync.Map

func (r routedEvidence) Get(ctx context.Context, environment string) (barrier.Record, error) {
	if _, ok := blind.Load(environment); ok {
		return barrier.Record{}, errors.New("the deletions webhook is down for this test")
	}
	return r.plain.Get(ctx, environment)
}

func (r routedEvidence) Resolve(ctx context.Context, environment string, ev barrier.Evidence) error {
	return r.plain.Resolve(ctx, environment, ev)
}

type hold struct {
	reached  chan struct{}
	release  chan struct{}
	reachOne sync.Once
	// create tells whether the held write is a CREATE, set before reached is closed.
	create bool
}

// holdCreate makes the holding webhook keep the operator's next write of name (a CREATE or
// an update), or the controller's next CREATE of it, waiting, after the barrier saw it, until the returned release is called.
func holdCreate(t *testing.T, name string) (reached <-chan struct{}, release func()) {
	t.Helper()
	h := &hold{reached: make(chan struct{}), release: make(chan struct{})}
	holds.Store(name, h)
	decided := make(chan struct{})
	cleanupDecisions.Store(name, decided)
	var once sync.Once
	release = func() { once.Do(func() { close(h.release) }) }
	// The API server calls the validating webhooks in parallel: the cleanup admission reads
	// the namespace of a CREATE, and a test that ends the namespace once the CREATE is held
	// must wait for that read too, or the read finds no namespace and refuses the write. An
	// update is not sent to the cleanup admission outside a namespace marked for cleanup.
	both := make(chan struct{})
	go func() {
		select {
		case <-h.reached:
		case <-h.release:
			return
		}
		if h.create {
			select {
			case <-decided:
			case <-h.release:
				return
			}
		}
		close(both)
	}()
	t.Cleanup(func() {
		cleanupDecisions.CompareAndDelete(name, decided)
		release()
		if v := holdExpired.Load(); v != nil && v.(string) == name {
			t.Errorf("the hold of %s expired before the test released it", name)
		}
	})
	return both, release
}

// breakWrite makes the holding webhook fail the next write of name at the transport, so the
// admission chain refuses it after the barrier has recorded it.
func breakWrite(t *testing.T, name string) {
	t.Helper()
	breaks.Store(name, struct{}{})
	t.Cleanup(func() { breaks.Delete(name) })
}

// cleanupDecisions holds, by object name, a channel closed once the cleanup admission has
// answered the first CREATE of that name (holdCreate).
var cleanupDecisions sync.Map

func recordCleanupDecisions(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
		review := &admissionv1.AdmissionReview{}
		if json.Unmarshal(body, review) == nil && review.Request != nil && review.Request.Operation == admissionv1.Create &&
			review.Request.Resource.Resource != "namespaces" {
			if v, ok := cleanupDecisions.LoadAndDelete(review.Request.Name); ok {
				close(v.(chan struct{}))
			}
		}
	})
}

func serveHold(w http.ResponseWriter, r *http.Request) {
	review := &admissionv1.AdmissionReview{}
	if err := json.NewDecoder(r.Body).Decode(review); err != nil || review.Request == nil {
		http.Error(w, "bad review", http.StatusBadRequest)
		return
	}
	var obj struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	_ = json.Unmarshal(review.Request.Object.Raw, &obj)
	if _, ok := breaks.LoadAndDelete(obj.Metadata.Name); ok {
		// The request ends with no answer: the API server fails the call to this webhook
		// (failure policy Fail) as it does a webhook that times out or dies. ErrAbortHandler
		// resets the stream over HTTP/2, which the API server speaks to webhooks, and closes
		// the connection over HTTP/1, with nothing logged.
		panic(http.ErrAbortHandler)
	}
	if v, ok := holds.Load(obj.Metadata.Name); ok {
		// Only the first CREATE of the name is held: a retry goes through at once.
		h, first := v.(*hold), false
		h.reachOne.Do(func() {
			h.create = review.Request.Operation == admissionv1.Create
			close(h.reached)
			first = true
		})
		if first {
			select {
			case <-h.release:
			case <-time.After(25 * time.Second):
				// A test that never releases its hold would see the write go through on
				// its own: refuse it and say so instead.
				holdExpired.Store(obj.Metadata.Name)
				out := &admissionv1.AdmissionReview{TypeMeta: review.TypeMeta, Response: &admissionv1.AdmissionResponse{
					UID: review.Request.UID, Allowed: false,
					Result: &metav1.Status{Code: http.StatusForbidden, Message: "the test never released its hold"}}}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(out)
				return
			}
		}
	}
	out := &admissionv1.AdmissionReview{TypeMeta: review.TypeMeta,
		Response: &admissionv1.AdmissionResponse{UID: review.Request.UID, Allowed: true}}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// startWebhooks serves the barrier and holding webhooks and registers them for the operator's
// writes in the test namespaces, then waits until the barrier webhook refuses an operator
// write that names no attempt.
func startWebhooks(ctx context.Context) (func(), error) {
	pair, caPEM, err := selfSigned("127.0.0.1")
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	handler, err := barrier.Handler(barrier.WebhookConfig{
		Writer:      operatorName,
		Controllers: []string{controllerName},
		System:      []string{systemCreatorName},
		Record:      routedRecord{plain: &barrier.Store{Client: admin, Namespace: platformNamespace, Exempt: harnessExempt()}},
		Namespaces:  admin,
		Evidence:    routedEvidence{plain: &barrier.Store{Client: admin, Namespace: platformNamespace, Exempt: harnessExempt()}},
		// A namespace of the tests is its own environment, unless it is named as one of none.
		Environment: func(_ context.Context, ns string) (string, bool, error) {
			if strings.HasPrefix(ns, fixturePrefix()+unknownEnvironmentPrefix) {
				return "", false, errors.New("the namespace cannot be read now")
			}
			return ns, !strings.HasPrefix(ns, fixturePrefix()+noEnvironmentPrefix), nil
		},
		References: annotatedRoutes,
	})
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/barrier", handler)
	mux.HandleFunc("/hold", serveHold)
	cleanup, err := barrier.CleanupAdmission{Operator: operatorName, Record: &barrier.Store{Client: admin, Namespace: platformNamespace, Exempt: harnessExempt()}, Namespaces: namespaceReads{admin}, Refused: countRefusal}.Handler()
	if err != nil {
		return nil, err
	}
	mux.Handle("/cleanup", recordCleanupDecisions(holdCleanupAnswer(cleanup)))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	barrierURL := fmt.Sprintf("https://%s/barrier", ln.Addr())
	barrierClient = admissionregistrationv1.WebhookClientConfig{URL: &barrierURL, CABundle: caPEM}

	ops := []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update}
	rules := []admissionregistrationv1.RuleWithOperations{
		{Operations: ops, Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"},
			Resources: []string{"configmaps"}, Scope: ptr.To(admissionregistrationv1.NamespacedScope)}},
		{Operations: ops, Rule: admissionregistrationv1.Rule{APIGroups: []string{widgetGroup()}, APIVersions: []string{"*"},
			Resources: []string{"widgets"}, Scope: ptr.To(admissionregistrationv1.NamespacedScope)}},
		// The hold of each environment's namespace, made and released by the operator.
		{Operations: ops, Rule: admissionregistrationv1.Rule{APIGroups: []string{rbacv1.GroupName}, APIVersions: []string{"v1"},
			Resources: []string{"rolebindings"}, Scope: ptr.To(admissionregistrationv1.NamespacedScope)}},
	}
	selector := &metav1.LabelSelector{MatchLabels: map[string]string{testLabel: fixtureID}}
	operatorOnly := []admissionregistrationv1.MatchCondition{{Name: "operator", Expression: fmt.Sprintf("request.userInfo.username == '%s'", operatorName)}}
	hook := func(name, path string, timeout int32, side admissionregistrationv1.SideEffectClass, match []admissionregistrationv1.MatchCondition) admissionregistrationv1.ValidatingWebhook {
		url := fmt.Sprintf("https://%s%s", ln.Addr(), path)
		return admissionregistrationv1.ValidatingWebhook{
			Name: name, ClientConfig: admissionregistrationv1.WebhookClientConfig{URL: &url, CABundle: caPEM},
			Rules: rules, NamespaceSelector: selector, MatchConditions: match,
			FailurePolicy: ptr.To(admissionregistrationv1.Fail), SideEffects: ptr.To(side),
			TimeoutSeconds: ptr.To(timeout), AdmissionReviewVersions: []string{"v1"},
		}
	}
	// The controller's CREATEs of ConfigMaps go to the holding webhook too, so a test can hold
	// one after the barrier saw it. Its updates do not: a request that creates and then, having
	// lost the race for the name, updates is held at its CREATE only.
	controllerCreateHold := hook("hold-controller.runtime.getloopscale.com", "/hold", 30, admissionregistrationv1.SideEffectClassNone,
		[]admissionregistrationv1.MatchCondition{{Name: "controller", Expression: fmt.Sprintf("request.userInfo.username == '%s'", controllerName)}})
	controllerCreateHold.Rules = []admissionregistrationv1.RuleWithOperations{{
		Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
		Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"},
			Resources: []string{"configmaps"}, Scope: ptr.To(admissionregistrationv1.NamespacedScope)}}}
	// The controllers' registration is production's, narrowed to the test namespaces.
	controllersURL := fmt.Sprintf("https://%s/barrier", ln.Addr())
	controllers := barrier.ControllerWebhook(admissionregistrationv1.WebhookClientConfig{URL: &controllersURL, CABundle: caPEM}, []string{controllerName})
	controllers.NamespaceSelector.MatchLabels = map[string]string{testLabel: fixtureID}
	// The system creators' registration is production's, narrowed to the test namespaces.
	systemURL := fmt.Sprintf("https://%s/barrier", ln.Addr())
	systemCreates := barrier.SystemWebhook(admissionregistrationv1.WebhookClientConfig{URL: &systemURL, CABundle: caPEM}, []string{systemCreatorName}, harnessExempt())
	systemCreates.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{testLabel: fixtureID}}
	deletionsURL := fmt.Sprintf("https://%s/barrier", ln.Addr())
	cleanupURL := fmt.Sprintf("https://%s/cleanup", ln.Addr())
	deletions := admissionregistrationv1.ValidatingWebhook{
		Name: barrier.DeletionsWebhookName, ClientConfig: admissionregistrationv1.WebhookClientConfig{URL: &deletionsURL, CABundle: caPEM},
		Rules: []admissionregistrationv1.RuleWithOperations{{Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Delete},
			Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"}, Scope: ptr.To(admissionregistrationv1.NamespacedScope)}}},
		NamespaceSelector: selector,
		FailurePolicy:     ptr.To(admissionregistrationv1.Ignore), SideEffects: ptr.To(admissionregistrationv1.SideEffectClassNoneOnDryRun),
		TimeoutSeconds: ptr.To(int32(5)), AdmissionReviewVersions: []string{"v1"},
	}
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: fixturePrefix() + "barrier-test"},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{
			hook(barrier.WebhookName, "/barrier", 10, admissionregistrationv1.SideEffectClassNoneOnDryRun, operatorOnly),
			controllers,
			hook("hold.runtime.getloopscale.com", "/hold", 30, admissionregistrationv1.SideEffectClassNone, operatorOnly),
			controllerCreateHold,
			deletions,
			systemCreates,
		},
	}
	// The barrier's server runs in the platform namespace, as in a cell; cleanupExempt stands
	// for a namespace a cell adds to the list.
	// Production's registrations, each narrowed to this process's fixtures: the processes
	// that share the API server each run their own, mutated, admission.
	for _, h := range barrier.CleanupWebhooks(admissionregistrationv1.WebhookClientConfig{URL: &cleanupURL, CABundle: caPEM},
		operatorName, harnessExempt()) {
		h.MatchConditions = append(h.MatchConditions, ownFixtures(h))
		cfg.Webhooks = append(cfg.Webhooks, h)
	}
	if err := admin.Create(ctx, cfg); err != nil {
		_ = srv.Close()
		return nil, fmt.Errorf("webhook configuration: %w", err)
	}
	stop := func() {
		// The configuration names this process's server, which is going away.
		_ = admin.Delete(context.Background(), cfg)
		_ = srv.Close()
	}
	// The API server picks the configuration up asynchronously.
	ns, err := newNamespace(ctx, "probe")
	if err != nil {
		stop()
		return nil, err
	}
	op, err := client.New(operatorCfg, client.Options{Scheme: scheme})
	if err != nil {
		stop()
		return nil, err
	}
	deadline := time.Now().Add(2 * time.Minute)
	for i := 0; ; i++ {
		err := op.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: fmt.Sprintf("probe-%d", i)}})
		if apierrors.IsForbidden(err) && strings.Contains(err.Error(), barrier.WebhookName) {
			return stop, nil
		}
		if time.Now().After(deadline) {
			stop()
			return nil, fmt.Errorf("the barrier webhook refused no write without an attempt within two minutes (last answer: %v)", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

var namespaceSeq atomic.Int64

// removeFixture removes what the process with fixture ID id left on the shared API server,
// however it ended: its webhook configurations, which name a server that is gone and fail
// closed, its custom resource definitions, and its namespaces, deleted and finalized (envtest
// runs no namespace controller).
func removeFixture(ctx context.Context, id string) error {
	// Its own User-Agent: the clean up of a fixture is no write of the fixture that runs it
	// (fixtureCollisions).
	cfg := rest.CopyConfig(adminCfg)
	cfg.UserAgent = "barrier-fixture-cleanup"
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	prefix := id + "-"
	hooks := &admissionregistrationv1.ValidatingWebhookConfigurationList{}
	if err := admin.List(ctx, hooks); err != nil {
		return err
	}
	for i := range hooks.Items {
		if h := &hooks.Items[i]; strings.HasPrefix(h.Name, prefix) {
			if err := admin.Delete(ctx, h); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("delete webhook configuration %s: %w", h.Name, err)
			}
		}
	}
	crds := &apiextensionsv1.CustomResourceDefinitionList{}
	if err := admin.List(ctx, crds); err != nil {
		return err
	}
	for i := range crds.Items {
		if c := &crds.Items[i]; c.Spec.Group == id+".barrier.test" {
			if err := admin.Delete(ctx, c); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("delete CRD %s: %w", c.Name, err)
			}
		}
	}
	nss := &corev1.NamespaceList{}
	if err := admin.List(ctx, nss); err != nil {
		return err
	}
	for i := range nss.Items {
		ns := &nss.Items[i]
		if !strings.HasPrefix(ns.Name, prefix) {
			continue
		}
		// The API server picks the deletion of the configurations up asynchronously: until it
		// does, the dead webhooks of the fixture refuse the writes they select, the finalize
		// of a namespace marked for cleanup among them.
		deadline := time.Now().Add(time.Minute)
		for {
			err := endNamespace(ctx, admin, ns.Name)
			if err == nil {
				break
			}
			if time.Now().After(deadline) {
				return err
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	return nil
}

// endNamespace deletes and finalizes a namespace.
func endNamespace(ctx context.Context, c client.Client, name string) error {
	ns := &corev1.Namespace{}
	if err := c.Get(ctx, client.ObjectKey{Name: name}, ns); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}
	if err := c.Delete(ctx, ns); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete namespace %s: %w", name, err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: name}, ns); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}
	ns.Spec.Finalizers = nil
	if err := c.SubResource("finalize").Update(ctx, ns); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("finalize namespace %s: %w", name, err)
	}
	return nil
}

// ownFixtures is the match condition that keeps a cleanup registration to this process's
// fixtures: by the name of a namespace written, or by the namespace of an object. It reads no
// label, so the registration's choice still reads nothing from the namespace cache.
func ownFixtures(h admissionregistrationv1.ValidatingWebhook) admissionregistrationv1.MatchCondition {
	field := "request.namespace"
	for _, r := range h.Rules {
		if r.Scope != nil && *r.Scope == admissionregistrationv1.ClusterScope {
			field = "request.name"
		}
	}
	return admissionregistrationv1.MatchCondition{Name: "own-fixtures", Expression: fmt.Sprintf("%s.startsWith(%q)", field, fixturePrefix())}
}

// harnessExempt is the one list of exempt namespaces of the harness: the cleanup admission's
// registration and every record store take it.
func harnessExempt() []string {
	return barrier.ExemptNamespaces(platformNamespace, append(burstBaseline(), cleanupExempt())...)
}

// cleanupExempt is a namespace the cleanup admission is not sent CREATEs in.
func cleanupExempt() string { return fixturePrefix() + "cleanup-exempt" }

// newNamespace creates a test namespace (the barrier fences it) and opens its record for
// generation 1. The namespace is its own environment.
func newNamespace(ctx context.Context, prefix string) (string, error) {
	name := fixtureName(prefix)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{testLabel: fixtureID, barrier.EnvironmentLabel: name}}}
	if err := admin.Create(ctx, ns); err != nil {
		return "", err
	}
	s := &barrier.Store{Client: admin, Namespace: platformNamespace, Exempt: harnessExempt()}
	return name, s.Open(ctx, name, 1, name)
}

func environment(t *testing.T, prefix string) string {
	t.Helper()
	ns, err := newNamespace(context.Background(), prefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer(t, ns).Hold(context.Background(), ns, operatorSubject); err != nil {
		t.Fatal(err)
	}
	return ns
}

// operatorSubject is the operator, as a binding names it.
var operatorSubject = rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: operatorName}

// writer is the operator's writer for an environment, at generation 1.
func writer(t *testing.T, env string) *barrier.Writer {
	t.Helper()
	reader, err := dynamic.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	return &barrier.Writer{Client: operatorClient(t), Dynamic: reader, Environment: env, Generation: 1,
		Record: &barrier.Store{Client: operatorClient(t), Namespace: platformNamespace, Exempt: harnessExempt()}, Audit: auditLog()}
}

func record(t *testing.T, env string) barrier.Record {
	t.Helper()
	r, err := (&barrier.Store{Client: admin, Namespace: platformNamespace, Exempt: harnessExempt()}).Get(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// pendingFor returns the pending attempts on the object named name.
func pendingFor(t *testing.T, env, name string) []barrier.Attempt {
	t.Helper()
	var out []barrier.Attempt
	r := record(t, env)
	for _, id := range r.PendingIDs() {
		if r.Pending[id].Name == name {
			out = append(out, r.Pending[id])
		}
	}
	return out
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func exists(t *testing.T, env, name string) bool {
	t.Helper()
	err := admin.Get(context.Background(), client.ObjectKey{Namespace: env, Name: name}, &corev1.ConfigMap{})
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

// faultKind is what the operator's transport does to the answer of the next write to a
// namespace: the request itself always goes on to the API server, on a context of its own,
// and runs to its end.
type faultKind int

const (
	// loseAnswer: the operator gets a broken connection instead of the answer (the process
	// died, or the network dropped the answer).
	loseAnswer faultKind = iota + 1
	// answerTimeout: the operator gets the 504 the API server's timeout filter sends while the
	// handler goes on running.
	answerTimeout
)

// detached is the request a fault took the answer of: done is closed when the API server
// answered it.
var detached sync.Map // namespace -> chan struct{}

func injectFault(t *testing.T, env string, f faultKind) (done <-chan struct{}) {
	t.Helper()
	ch := make(chan struct{})
	detached.Store(env, ch)
	faults.Store(env, f)
	return ch
}

type faultTransport struct{ next http.RoundTripper }

func (t faultTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost && req.Method != http.MethodPut {
		return t.next.RoundTrip(req)
	}
	var ns string
	if _, rest, ok := strings.Cut(req.URL.Path, "/namespaces/"); ok {
		ns, _, _ = strings.Cut(rest, "/")
	}
	v, ok := faults.LoadAndDelete(ns)
	if !ok {
		return t.next.RoundTrip(req)
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	out := req.Clone(context.WithoutCancel(req.Context()))
	out.Body = io.NopCloser(bytes.NewReader(body))
	done, _ := detached.Load(ns)
	go func() {
		resp, err := t.next.RoundTrip(out)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		close(done.(chan struct{}))
	}()
	if v.(faultKind) == loseAnswer {
		return nil, errors.New("injected: the connection broke before the answer arrived")
	}
	status := metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusFailure,
		Code: http.StatusGatewayTimeout, Reason: metav1.StatusReasonTimeout, Message: "injected: the request did not finish in time"}
	b, _ := json.Marshal(status)
	return &http.Response{StatusCode: http.StatusGatewayTimeout, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(bytes.NewReader(b)), Request: req}, nil
}

// auditLog reads the test API server's audit log file through the barrier's own file source.
func auditLog() barrier.AuditLog {
	return barrier.ScannedAuditLog{Source: barrier.AuditFile{Path: auditPath}}
}

// hookedClient runs before ahead of every update of a record: the point between a decision's
// read of the record and its conditional write.
type hookedClient struct {
	client.Client
	before func()
}

func (c hookedClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if c.before != nil {
		c.before()
	}
	return c.Client.Update(ctx, obj, opts...)
}

func verifier(t *testing.T) *barrier.Verifier {
	t.Helper()
	disc, err := discovery.NewDiscoveryClientForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	return &barrier.Verifier{Client: admin, Discovery: ownDiscovery{disc}, Dynamic: dyn}
}

// ownDiscovery leaves out the resources of the other processes on the shared API server: their
// definitions come and go, and change the versions they serve, while this process lists. In a
// cell there are no such processes.
type ownDiscovery struct{ discovery.DiscoveryInterface }

func foreignGroup(group string) bool {
	return strings.HasSuffix(group, ".barrier.test") && group != widgetGroup()
}

func (d ownDiscovery) ServerPreferredNamespacedResources() ([]*metav1.APIResourceList, error) {
	lists, err := d.DiscoveryInterface.ServerPreferredNamespacedResources()
	var failed *discovery.ErrGroupDiscoveryFailed
	if errors.As(err, &failed) {
		own := map[schema.GroupVersion]error{}
		for gv, e := range failed.Groups {
			if !foreignGroup(gv.Group) {
				own[gv] = e
			}
		}
		if len(own) == 0 {
			err = nil
		} else {
			err = &discovery.ErrGroupDiscoveryFailed{Groups: own}
		}
	}
	out := make([]*metav1.APIResourceList, 0, len(lists))
	for _, l := range lists {
		gv, perr := schema.ParseGroupVersion(l.GroupVersion)
		if perr == nil && foreignGroup(gv.Group) {
			continue
		}
		out = append(out, l)
	}
	return out, err
}

// deleteEnvironment closes an environment, deletes its namespace and what it holds (playing
// the namespace controller), and ends it with the proof that the namespace is empty.
func deleteEnvironment(t *testing.T, env string) {
	t.Helper()
	ctx := context.Background()
	if err := adminStore().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: env}}); err != nil {
		t.Fatal(err)
	}
	controllerDeletesHold(t, env)
	if err := admin.DeleteAllOf(ctx, &corev1.ConfigMap{}, client.InNamespace(env)); err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, resource := range []string{"widgets", "widgetlists"} {
		gvr := schema.GroupVersionResource{Group: widgetGroup(), Version: "v1", Resource: resource}
		if err := dyn.Resource(gvr).Namespace(env).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := verifier(t).Finish(ctx, adminStore(), env); err != nil {
		t.Fatalf("the end of %s: %v", env, err)
	}
	if r := record(t, env); r.Phase != barrier.PhaseDeleted {
		t.Fatalf("%s is %s", env, r.Phase)
	}
}

func selfSigned(ip string) (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "barrier-test"},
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

// cleanupGate holds the answer to the next namespace CREATE it names, after the cleanup
// admission decided it: the CREATE is admitted on the record as the admission read it, and
// the API server stores it only once the gate opens, as when a request is slow between its
// admission and its storage.
var cleanupGate struct {
	sync.Mutex
	name    string
	decided chan struct{}
	open    chan struct{}
}

// gateCleanupCreate arms the gate for the next CREATE of namespace name. It returns a channel
// closed once the admission decided that CREATE, and a function that lets it go on.
func gateCleanupCreate(name string) (decided <-chan struct{}, open func()) {
	cleanupGate.Lock()
	defer cleanupGate.Unlock()
	cleanupGate.name = name
	cleanupGate.decided, cleanupGate.open = make(chan struct{}), make(chan struct{})
	var once sync.Once
	opened := cleanupGate.open
	return cleanupGate.decided, func() { once.Do(func() { close(opened) }) }
}

func holdCleanupAnswer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		review := &admissionv1.AdmissionReview{}
		_ = json.Unmarshal(body, review)
		var decided, open chan struct{}
		cleanupGate.Lock()
		if req := review.Request; req != nil && cleanupGate.name != "" && req.Operation == admissionv1.Create &&
			req.Resource.Resource == "namespaces" && req.Name == cleanupGate.name {
			decided, open = cleanupGate.decided, cleanupGate.open
			cleanupGate.name = ""
		}
		cleanupGate.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		if decided == nil {
			next.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		close(decided)
		<-open
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
}
