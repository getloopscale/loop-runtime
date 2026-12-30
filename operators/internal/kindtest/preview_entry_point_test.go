// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
)

// previewPort is the preview entry point's container port, on the router pod's loopback
// (infra/helm/traefik/values.yaml), the operator's --router-preview-port default.
const previewPort = "9002"

// instanceHeader is the header a preview route matches, naming the workload instance.
const instanceHeader = celldelivery.InstanceHeader

// previewNamespace is a namespace of the run with two backend pods, stable and candidate,
// each behind a Service of its name.
func previewNamespace(t *testing.T, prefix string) string {
	t.Helper()
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: prefix + "-" + runID, Labels: map[string]string{runLabel: runID}}}
	if err := admin.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), ns) })
	for _, name := range []string{"stable", "candidate"} {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: name, Labels: map[string]string{"backend": name}},
			Spec: corev1.PodSpec{TerminationGracePeriodSeconds: new(int64), Containers: []corev1.Container{{
				Name: "app", Image: backendImage(t), ImagePullPolicy: corev1.PullNever, Args: []string{"-listen=0.0.0.0:8080"},
				Ports: []corev1.ContainerPort{{ContainerPort: 8080}},
			}}},
		}
		svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: name},
			Spec: corev1.ServiceSpec{Selector: map[string]string{"backend": name}, Ports: []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080)}}}}
		for _, o := range []client.Object{pod, svc} {
			if err := admin.Create(ctx, o); err != nil {
				t.Fatal(err)
			}
		}
	}
	return ns.Name
}

func previewRoute(ns, name string, entryPoints []any, match, service string, tlsSpec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
		"metadata": map[string]any{"namespace": ns, "name": name},
		"spec": map[string]any{"entryPoints": entryPoints, "tls": tlsSpec, "routes": []any{map[string]any{
			"kind": "Rule", "match": match,
			"services": []any{map[string]any{"name": service, "port": int64(80)}},
		}}},
	}}
}

func runningRouters(t *testing.T) []corev1.Pod {
	t.Helper()
	pods, err := kube(t).CoreV1().Pods(routerNamespace).List(context.Background(), metav1.ListOptions{LabelSelector: routerSelector})
	if err != nil {
		t.Fatal(err)
	}
	var running []corev1.Pod
	for _, p := range pods.Items {
		if p.Status.Phase == corev1.PodRunning && p.DeletionTimestamp == nil {
			running = append(running, p)
		}
	}
	if len(running) < 2 {
		t.Fatalf("%d running router pods, want the cell's two", len(running))
	}
	return running
}

func kube(t *testing.T) kubernetes.Interface {
	t.Helper()
	k, err := kubernetes.NewForConfig(operatorCfg)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

type routerState struct {
	Status      string   `json:"status"`
	EntryPoints []string `json:"entryPoints"`
	Error       []string `json:"error"`
}

// routerOf is the state a router pod gives the router Traefik built from IngressRoute ns/name.
func routerOf(ctx context.Context, t *testing.T, pod corev1.Pod, ns, name string) (routerState, bool, error) {
	raw, err := operatorRouters(t).Rawdata(ctx, pod)
	if err != nil {
		return routerState{}, false, err
	}
	var rc struct {
		Routers map[string]routerState `json:"routers"`
	}
	if err := json.Unmarshal(raw, &rc); err != nil {
		return routerState{}, false, err
	}
	for key, r := range rc.Routers {
		if strings.HasPrefix(key, ns+"-"+name+"-") && strings.HasSuffix(key, "@kubernetescrd") {
			return r, true, nil
		}
	}
	return routerState{}, false, nil
}

// waitRouter waits until every router pod built the router of IngressRoute ns/name and ok holds
// for its state.
func waitRouter(t *testing.T, pods []corev1.Pod, ns, name string, ok func(routerState) bool) map[string]routerState {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		got := map[string]routerState{}
		for _, pod := range pods {
			r, found, err := routerOf(ctx, t, pod, ns, name)
			if err == nil && found && ok(r) {
				got[pod.Name] = r
			}
		}
		if len(got) == len(pods) {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("within two minutes only %d of %d router pods built %s/%s as wanted: %+v", len(got), len(pods), ns, name, got)
		}
		time.Sleep(time.Second)
	}
}

// forward forwards a local port to port of pod through the API server as the operator, until
// the test ends, and returns the local address.
func forward(t *testing.T, pod corev1.Pod, port string) string {
	t.Helper()
	address, stop := forwardOnce(t, pod, port)
	t.Cleanup(stop)
	return address
}

// forwardOnce forwards a local port to port of pod through the API server as the operator and
// returns the local address and the stop of the forward. A refused TLS handshake resets the
// connection, and client-go's forwarder can open no stream after that (error creating
// forwarding stream: Timeout occurred), so a check whose answer may be a refusal asks through
// a forward of its own.
func forwardOnce(t *testing.T, pod corev1.Pod, port string) (string, func()) {
	t.Helper()
	transport, upgrader, err := spdy.RoundTripperFor(operatorCfg)
	if err != nil {
		t.Fatal(err)
	}
	url := kube(t).CoreV1().RESTClient().Post().Resource("pods").Namespace(pod.Namespace).Name(pod.Name).SubResource("portforward").URL()
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, url)
	stopCh, ready := make(chan struct{}), make(chan struct{})
	stop := sync.OnceFunc(func() { close(stopCh) })
	fw, err := portforward.NewOnAddresses(dialer, []string{"127.0.0.1"}, []string{"0:" + port}, stopCh, ready, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	failed := make(chan error, 1)
	go func() { failed <- fw.ForwardPorts() }()
	select {
	case <-ready:
	case err := <-failed:
		stop()
		t.Fatalf("port forward to %s:%s: %v", pod.Name, port, err)
	case <-time.After(30 * time.Second):
		stop()
		t.Fatalf("port forward to %s:%s: not ready in 30s", pod.Name, port)
	}
	ports, err := fw.GetPorts()
	if err != nil || len(ports) != 1 {
		stop()
		t.Fatalf("port forward to %s:%s: %v %v", pod.Name, port, ports, err)
	}
	return fmt.Sprintf("127.0.0.1:%d", ports[0].Local), stop
}

// askPod is ask through a port forward of its own to port of pod.
func askPod(t *testing.T, pod corev1.Pod, port, host string, cert *tls.Certificate, instance string) (int, string, error) {
	t.Helper()
	address, stop := forwardOnce(t, pod, port)
	defer stop()
	return ask(address, host, cert, instance)
}

// ask sends GET / for host to address over TLS, with the client certificate when cert is not
// nil and the instance header when instance is not empty, and returns the status and the
// backend pod that answered (X-Pod).
func ask(address, host string, cert *tls.Certificate, instance string) (int, string, error) {
	cfg := &tls.Config{ServerName: host, InsecureSkipVerify: true} //nolint:gosec // the routers' default certificate in kind
	if cert != nil {
		cfg.Certificates = []tls.Certificate{*cert}
	}
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true}}
	req, err := http.NewRequest(http.MethodGet, "https://"+address+"/", nil)
	if err != nil {
		return 0, "", err
	}
	req.Host = host
	if instance != "" {
		req.Header.Set(instanceHeader, instance)
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, resp.Header.Get("X-Pod"), nil
}

// untilRouter is untilNil for a check through router pod pod: when the check fails and the pod
// is no longer the one the test listed (deleted, or replaced under its name), the test fails
// naming the replacement, because the check's port forward died with the pod and says nothing
// of the routes.
func untilRouter(t *testing.T, pod corev1.Pod, what string, f func() error) {
	t.Helper()
	untilNil(t, what, func() error {
		err := f()
		if err == nil {
			return nil
		}
		current, getErr := kube(t).CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		if getErr != nil || current.UID != pod.UID || current.DeletionTimestamp != nil {
			t.Fatalf("router pod %s (uid %s) was replaced or removed during the test, so its port forward is gone: %v (last check: %v)", pod.Name, pod.UID, getErr, err)
		}
		return err
	})
}

// untilNil polls f until it returns nil, for two minutes.
func untilNil(t *testing.T, what string, f func() error) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		err := f()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %v", what, err)
		}
		time.Sleep(time.Second)
	}
}

// A router chart without the preview entry point disables a route that names it, on every
// router pod, and serves its host on no other entry point: a twin the operator writes before
// the chart has the entry point reaches no client. The control, the same route on websecure,
// is enabled and answers, so the refusal comes from the entry point and nothing else.
func TestARouteOnAnEntryPointTheRoutersLackIsDisabledByEveryRouter(t *testing.T) {
	ctx := context.Background()
	ns := previewNamespace(t, "preview-unknown")
	host := "preview-unknown-" + runID + ".apps.kind.test"
	const entryPoint = "preview-absent"
	twin := previewRoute(ns, "twin", []any{entryPoint}, "Host(`"+host+"`)", "candidate", map[string]any{})
	control := previewRoute(ns, "control", []any{"websecure"}, "Host(`control-"+host+"`)", "candidate", map[string]any{})
	for _, o := range []client.Object{twin, control} {
		if err := admin.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	pods := runningRouters(t)
	waitRouter(t, pods, ns, "control", func(r routerState) bool { return r.Status == "enabled" })
	states := waitRouter(t, pods, ns, "twin", func(r routerState) bool { return r.Status != "" })
	for pod, r := range states {
		if r.Status != "disabled" || !strings.Contains(strings.Join(r.Error, "; "), `entryPoint "`+entryPoint+`" doesn't exist`) {
			t.Errorf("router pod %s: router %+v, want disabled because entryPoint %q doesn't exist", pod, r, entryPoint)
		}
	}
	for _, pod := range pods {
		public := forward(t, pod, "8443")
		code, from, err := ask(public, host, nil, "")
		if err != nil || code != http.StatusNotFound || from != "" {
			t.Errorf("router pod %s on websecure: %d from %q (%v), want 404 from no backend", pod.Name, code, from, err)
		}
		untilRouter(t, pod, pod.Name+": control on websecure", func() error {
			code, from, err := ask(public, "control-"+host, nil, "")
			if err != nil || code != http.StatusOK || from != "candidate" {
				return fmt.Errorf("%d from %q (%v), want 200 from candidate", code, from, err)
			}
			return nil
		})
	}
}

// The preview entry point and websecure take one host with TLS options of their own: websecure
// keeps requiring the client certificate its TLSOption names, as prod-host's default does,
// while preview answers the prober, which sends none. On preview the instance header picks
// the twin, so two twins of one host never compete.
//
// The controls show each answer comes from the TLSOption the route names, so the test fails if
// the options stop taking effect: on a second host, websecure without the client certificate
// option answers without one, and a twin on preview that names it refuses the handshake.
func TestThePreviewEntryPointServesAHostWithoutTheClientCertificateWebsecureRequires(t *testing.T) {
	ctx := context.Background()
	ns := previewNamespace(t, "preview-tls")
	host := "preview-tls-" + runID + ".apps.kind.test"
	caPEM, clientCert := clientCA(t)
	ca := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "client-ca"}, Data: map[string][]byte{"ca.crt": caPEM}}
	mtls := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "TLSOption",
		"metadata": map[string]any{"namespace": ns, "name": "mtls"},
		"spec": map[string]any{"minVersion": "VersionTLS12", "clientAuth": map[string]any{
			"secretNames": []any{"client-ca"}, "clientAuthType": "RequireAndVerifyClientCert",
		}},
	}}
	plain := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "TLSOption",
		"metadata": map[string]any{"namespace": ns, "name": "preview"},
		"spec":     map[string]any{"minVersion": "VersionTLS12"},
	}}
	stable := previewRoute(ns, "stable", []any{"websecure"}, "Host(`"+host+"`)", "stable",
		map[string]any{"options": map[string]any{"name": "mtls", "namespace": ns}})
	twinB := previewRoute(ns, "twin-b", []any{celldelivery.PreviewEntryPoint}, "Host(`"+host+"`) && Header(`"+instanceHeader+"`, `b`)", "candidate",
		map[string]any{"options": map[string]any{"name": "preview", "namespace": ns}})
	twinA := previewRoute(ns, "twin-a", []any{celldelivery.PreviewEntryPoint}, "Host(`"+host+"`) && Header(`"+instanceHeader+"`, `a`)", "stable",
		map[string]any{"options": map[string]any{"name": "preview", "namespace": ns}})
	control := "preview-tls-control-" + runID + ".apps.kind.test"
	openStable := previewRoute(ns, "control-stable", []any{"websecure"}, "Host(`"+control+"`)", "stable", map[string]any{})
	closedTwin := previewRoute(ns, "control-twin", []any{celldelivery.PreviewEntryPoint}, "Host(`"+control+"`) && Header(`"+instanceHeader+"`, `b`)", "candidate",
		map[string]any{"options": map[string]any{"name": "mtls", "namespace": ns}})
	for _, o := range []client.Object{ca, mtls, plain, stable, twinB, twinA, openStable, closedTwin} {
		if err := admin.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	pods := runningRouters(t)
	for _, name := range []string{"stable", "twin-b", "twin-a", "control-stable", "control-twin"} {
		waitRouter(t, pods, ns, name, func(r routerState) bool { return r.Status == "enabled" })
	}
	for _, pod := range pods {
		untilRouter(t, pod, pod.Name+": websecure without a client certificate", func() error {
			_, _, err := askPod(t, pod, "8443", host, nil, "")
			if err == nil || !strings.Contains(err.Error(), "certificate required") {
				return fmt.Errorf("got %v, want the handshake refused for want of a client certificate", err)
			}
			return nil
		})
		untilRouter(t, pod, pod.Name+": websecure with the client certificate", func() error {
			code, from, err := askPod(t, pod, "8443", host, &clientCert, "")
			if err != nil || code != http.StatusOK || from != "stable" {
				return fmt.Errorf("%d from %q (%v), want 200 from stable", code, from, err)
			}
			return nil
		})
		for instance, want := range map[string]string{"b": "candidate", "a": "stable"} {
			untilRouter(t, pod, pod.Name+": preview for instance "+instance, func() error {
				code, from, err := askPod(t, pod, previewPort, host, nil, instance)
				if err != nil || code != http.StatusOK || from != want {
					return fmt.Errorf("%d from %q (%v), want 200 from %s", code, from, err, want)
				}
				return nil
			})
		}
		code, from, err := askPod(t, pod, previewPort, host, nil, "")
		if err != nil || code != http.StatusNotFound || from != "" {
			t.Errorf("router pod %s on preview with no instance header: %d from %q (%v), want 404", pod.Name, code, from, err)
		}
		untilRouter(t, pod, pod.Name+": control, websecure with no client certificate option", func() error {
			code, from, err := askPod(t, pod, "8443", control, nil, "")
			if err != nil || code != http.StatusOK || from != "stable" {
				return fmt.Errorf("%d from %q (%v), want 200 from stable without a client certificate", code, from, err)
			}
			return nil
		})
		untilRouter(t, pod, pod.Name+": control, a twin on preview that names the client certificate option", func() error {
			_, _, err := askPod(t, pod, previewPort, control, nil, "b")
			if err == nil || !strings.Contains(err.Error(), "certificate required") {
				return fmt.Errorf("got %v, want the handshake refused for want of a client certificate", err)
			}
			return nil
		})
	}
}

// clientCA is a CA's certificate in PEM and a client certificate it signed.
func clientCA(t *testing.T) ([]byte, tls.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "preview-test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "preview-test-client"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
