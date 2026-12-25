// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Cell identity (#1094): the cells that deliver by operator reach core's cell gateway with a
// client certificate of their own, and a renewal of either side's certificate reaches the
// running process without a restart.
//
// For each cell of LOOP_RUNTIME_DOGFOOD_CELL_IDENTITY_CELLS the journey checks that the
// certificate cert-manager wrote for its delivery agent names the cell's SPIFFE ID alone and
// chains to the CA the gateway trusts, and that the cell trusts the certificate the gateway
// serves. It then waits for the gateway to log a connection of the cell with that
// certificate's serial: the gateway logs a connection once it authenticated the certificate
// and found the cell's status served. Last, it renews every certificate as `cmctl renew`
// does and waits for the gateway to serve its new certificate and to log each cell with its
// new serial, while no pod of the agents or the API restarted.
//
// The journey reads certificates, never keys. Its renewals are what cert-manager does on its
// own every 16 hours; it creates nothing to clean up.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=cell-identity
package dogfood

import (
	"context"
	"crypto/x509"
	"fmt"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// cellIdentityBudget is the group's recorded time (staging-journey-durations.json): a
	// renewal, the kubelet's sync of the Secret volumes, and the agent's next connection,
	// which it opens at least every LOOP_RUNTIME_CELL_GATEWAY_MAX_CONNECTION_AGE (5 minutes).
	cellIdentityBudget = 12 * time.Minute
	// newConnectionTimeout is the connection age, a claim interval and the kubelet's sync of a
	// Secret volume (about a minute).
	newConnectionTimeout = 7 * time.Minute
	renewalTimeout       = 3 * time.Minute
	// apiLogWindow covers newConnectionTimeout.
	apiLogWindow = "10m"
)

var _ = Describe("Cell identity", Label("live", "dogfood", "cell-identity"), Ordered, func() {
	var (
		ctx         context.Context
		cancel      context.CancelFunc
		core        string
		cells       []string
		trustDomain string
		gatewayAddr string
		gatewayCAs  []*x509.Certificate
	)

	gatewayConnections := func(ctx context.Context) ([]GatewayConnection, error) {
		out, err := HostKubectl(ctx, "--context", core, "-n", PlatformNamespace, "logs",
			"-l", "app.kubernetes.io/name=loop-runtime-api,app.kubernetes.io/instance=loop-runtime-api",
			"-c", "api", "--since="+apiLogWindow, "--tail=-1", "--max-log-requests=10")
		if err != nil {
			return nil, fmt.Errorf("read the API's log on %s: %w", core, err)
		}
		return GatewayConnections(out), nil
	}
	// waitForConnection waits for the gateway to log cell with serial, after since.
	waitForConnection := func(cell, serial string, since time.Time) {
		Expect(WaitFor(ctx, fmt.Sprintf("the gateway logs %s connecting with certificate %s", cell, serial), newConnectionTimeout, 15*time.Second,
			func(ctx context.Context) (bool, string) {
				connections, err := gatewayConnections(ctx)
				if err != nil {
					return false, err.Error()
				}
				var seen []string
				for _, c := range connections {
					if c.CellID != cell {
						continue
					}
					if c.Serial == serial && !c.Time.Before(since) {
						return true, ""
					}
					seen = append(seen, c.Serial+" at "+c.Time.Format(time.RFC3339))
				}
				return false, fmt.Sprintf("%s connected with %v", cell, seen)
			})).To(Succeed())
	}
	// restarts maps each pod of selector on kubeContext to its containers' restarts.
	restarts := func(kubeContext, selector string) map[string]string {
		out, err := HostKubectl(ctx, "--context", kubeContext, "-n", PlatformNamespace, "get", "pods", "-l", selector,
			"-o", `jsonpath={range .items[*]}{.metadata.name}{" "}{.status.containerStatuses[*].restartCount}{"\n"}{end}`)
		Expect(err).ToNot(HaveOccurred(), "%s: list the pods of %s", kubeContext, selector)
		pods := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			name, count, _ := strings.Cut(line, " ")
			pods[name] = count
		}
		Expect(pods).ToNot(BeEmpty(), "%s: no pod of %s", kubeContext, selector)
		return pods
	}
	certificateReady := func(kubeContext, name string) (bool, string) {
		out, err := HostKubectl(ctx, "--context", kubeContext, "-n", PlatformNamespace, "get", "certificate", name,
			"-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status} {.status.conditions[?(@.type=="Ready")].message}`)
		if err != nil {
			return false, err.Error()
		}
		return strings.HasPrefix(out, "True"), fmt.Sprintf("%s: Certificate %s: %s", kubeContext, name, out)
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), cellIdentityBudget)
		DeferCleanup(func() { cancel() })
		core = os.Getenv(CoreContextEnv)
		Expect(core).ToNot(BeEmpty(), "set %s: the gateway runs on core", CoreContextEnv)
		cells = strings.Fields(os.Getenv(CellIdentityCellsEnv))
		Expect(cells).ToNot(BeEmpty(), "set %s to the cells that deliver by operator", CellIdentityCellsEnv)
		trustDomain = os.Getenv(CellIdentityTrustDomainEnv)
		Expect(trustDomain).ToNot(BeEmpty(), "set %s", CellIdentityTrustDomainEnv)

		var err error
		_, gatewayCAs, err = ReadCertificateSecret(ctx, HostKubectl, core, PlatformNamespace, CellGatewayTLSSecret)
		Expect(err).ToNot(HaveOccurred())
		Expect(gatewayCAs).ToNot(BeEmpty(), "the gateway's Secret holds no CA: it would trust no cell")
		nodePort, err := HostKubectl(ctx, "--context", core, "-n", PlatformNamespace, "get", "service", CellGatewayService,
			"-o", "jsonpath={.spec.ports[0].nodePort}")
		Expect(err).ToNot(HaveOccurred(), "read the gateway's NodePort on %s", core)
		node, err := HostKubectl(ctx, "--context", core, "get", "nodes", "-l", "!node-role.kubernetes.io/control-plane",
			"-o", `jsonpath={.items[0].status.addresses[?(@.type=="InternalIP")].address}`)
		Expect(err).ToNot(HaveOccurred(), "read a worker node of %s", core)
		Expect(strings.TrimSpace(nodePort)).ToNot(BeEmpty(), "the gateway's Service on %s has no NodePort", core)
		gatewayAddr = strings.TrimSpace(node) + ":" + strings.TrimSpace(nodePort)
		By("the gateway answers the cells at " + gatewayAddr)
	})

	It("gives each cell a certificate of its ID alone, which the gateway and the cell trust", func() {
		for _, cell := range cells {
			ready, detail := certificateReady(cell, CellCredentialsSecret)
			Expect(ready).To(BeTrue(), detail)
			leaf, cellCAs, err := ReadCertificateSecret(ctx, HostKubectl, cell, PlatformNamespace, CellCredentialsSecret)
			Expect(err).ToNot(HaveOccurred())
			Expect(CheckCellCertificate(leaf, gatewayCAs, trustDomain, cell)).To(Succeed(), "against the CA the gateway trusts")
			By(fmt.Sprintf("%s: certificate %s names %s", cell, SerialHex(leaf), leaf.URIs[0]))

			// The CA the cell was given is the one that issues the gateway's certificate.
			cellRoots := x509.NewCertPool()
			for _, ca := range cellCAs {
				cellRoots.AddCert(ca)
			}
			served, err := ServedCertificate(ctx, gatewayAddr, CellGatewayServerName, cellRoots)
			Expect(err).ToNot(HaveOccurred(), "%s: the cell does not trust the gateway's certificate", cell)
			By(fmt.Sprintf("%s: trusts the gateway's certificate %s", cell, SerialHex(served)))
		}
	})

	It("admits each cell's agent with its certificate", func() {
		for _, cell := range cells {
			out, err := HostKubectl(ctx, "--context", cell, "-n", PlatformNamespace, "get", "deployment", DeliveryAgentDeployment,
				"-o", "jsonpath={.status.readyReplicas}/{.spec.replicas}")
			Expect(err).ToNot(HaveOccurred(), "%s: read the delivery agent", cell)
			ready, want, _ := strings.Cut(out, "/")
			Expect(ready).To(Equal(want), "%s: the delivery agent has %s pods ready", cell, out)

			leaf, _, err := ReadCertificateSecret(ctx, HostKubectl, cell, PlatformNamespace, CellCredentialsSecret)
			Expect(err).ToNot(HaveOccurred())
			waitForConnection(cell, SerialHex(leaf), time.Time{})
		}
	})

	It("reaches the agents and the gateway with renewed certificates, without a restart", func() {
		const agentPods = "app.kubernetes.io/name=" + DeliveryAgentDeployment
		const apiPods = "app.kubernetes.io/name=loop-runtime-api,app.kubernetes.io/instance=loop-runtime-api"
		before := map[string]map[string]string{core: restarts(core, apiPods)}
		old := map[string]string{}
		for _, cell := range cells {
			before[cell] = restarts(cell, agentPods)
			leaf, _, err := ReadCertificateSecret(ctx, HostKubectl, cell, PlatformNamespace, CellCredentialsSecret)
			Expect(err).ToNot(HaveOccurred())
			old[cell] = SerialHex(leaf)
		}
		gatewayLeaf, _, err := ReadCertificateSecret(ctx, HostKubectl, core, PlatformNamespace, CellGatewayTLSSecret)
		Expect(err).ToNot(HaveOccurred())
		old[core] = SerialHex(gatewayLeaf)

		renewed := time.Now()
		Expect(RenewCertificate(ctx, HostKubectl, core, PlatformNamespace, CellGatewayService, renewed)).To(Succeed())
		for _, cell := range cells {
			Expect(RenewCertificate(ctx, HostKubectl, cell, PlatformNamespace, CellCredentialsSecret, renewed)).To(Succeed())
		}

		current := map[string]string{
			core: waitForRenewal(ctx, core, CellGatewayService, CellGatewayTLSSecret, old[core], certificateReady),
		}
		for _, cell := range cells {
			current[cell] = waitForRenewal(ctx, cell, CellCredentialsSecret, CellCredentialsSecret, old[cell], certificateReady)
		}

		// The gateway serves its new certificate: it read the files again.
		roots := x509.NewCertPool()
		for _, ca := range gatewayCAs {
			roots.AddCert(ca)
		}
		Expect(WaitFor(ctx, "the gateway serves certificate "+current[core], newConnectionTimeout, 10*time.Second, func(ctx context.Context) (bool, string) {
			served, err := ServedCertificate(ctx, gatewayAddr, CellGatewayServerName, roots)
			if err != nil {
				return false, err.Error()
			}
			return SerialHex(served) == current[core], "serves " + SerialHex(served)
		})).To(Succeed())
		serving := time.Now()

		// Each agent connects with its new certificate, to the gateway's new one: a connection
		// opened after the gateway was seen serving it.
		for _, cell := range cells {
			waitForConnection(cell, current[cell], serving)
		}

		for kubeContext, pods := range before {
			selector := agentPods
			if kubeContext == core {
				selector = apiPods
			}
			Expect(restarts(kubeContext, selector)).To(Equal(pods), "%s: a pod of %s restarted or was replaced after the renewal", kubeContext, selector)
		}
	})
})

// waitForRenewal waits for the Certificate to be Ready with a serial other than old in its
// Secret, and returns that serial.
func waitForRenewal(ctx context.Context, kubeContext, certificate, secret, old string, ready func(string, string) (bool, string)) string {
	var serial string
	Expect(WaitFor(ctx, fmt.Sprintf("%s: Certificate %s is issued again", kubeContext, certificate), renewalTimeout, 5*time.Second,
		func(ctx context.Context) (bool, string) {
			leaf, _, err := ReadCertificateSecret(ctx, HostKubectl, kubeContext, PlatformNamespace, secret)
			if err != nil {
				return false, err.Error()
			}
			serial = SerialHex(leaf)
			isReady, detail := ready(kubeContext, certificate)
			return serial != old && isReady, fmt.Sprintf("serial %s (was %s); %s", serial, old, detail)
		})).To(Succeed())
	By(fmt.Sprintf("%s: %s renewed from %s to %s", kubeContext, certificate, old, serial))
	return serial
}
