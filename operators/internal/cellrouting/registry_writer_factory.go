// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellrouting

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

// RegistryWriterFactory returns, for a cell, a client that acts on the cell as its registry
// writer: the identity alone allowed to create the cell's delivery namespaces and write its
// EnvironmentRegistrations and CellEnvironments (loop-runtime-admission-policies,
// vap-cell-registry.yaml). It is not the client RuntimeClientFactory returns, which acts as
// the identity of the cell's GitOps path and which the cell refuses those writes.
type RegistryWriterFactory interface {
	RegistryWriterFor(ctx context.Context, cellID string) (client.Client, error)
}

// RegistryWriterTokenLifetime is the lifetime of each registry writer token the platform asks
// a cell for. The factory renews a token once half of its lifetime has passed, so a token
// always has at least half a lifetime left while the operator runs, and the alert on
// loop_runtime_registry_writer_token_expiry_timestamp_seconds fires with a quarter left.
const RegistryWriterTokenLifetime = 24 * time.Hour

// registryWriterRenewInterval is how often the factory looks at every cell that delivers by
// operator, so a token is renewed even when no environment of the cell reconciles.
const registryWriterRenewInterval = 10 * time.Minute

var (
	// ErrNoRegistryWriter is returned for a cell whose ClusterCredential names no registry
	// writer: a GitOps cell, which the registry writer never reaches.
	ErrNoRegistryWriter = errors.New("the cell's ClusterCredential names no registry writer")
	// ErrRegistryWriterTokenExpired is returned when the registry writer's token has expired:
	// no renewal can use it, and the cell is reached again once the bootstrap issues a new one.
	ErrRegistryWriterTokenExpired = errors.New("the registry writer's token has expired")
	// ErrRegistryWriterToken is returned for a kubeconfig whose token is not a bound
	// ServiceAccount token the factory can read the lifetime and the ServiceAccount of.
	ErrRegistryWriterToken = errors.New("the registry writer's kubeconfig carries no bound ServiceAccount token")
)

var (
	registryWriterTokenExpiry = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "loop_runtime_registry_writer_token_expiry_timestamp_seconds",
		Help: "When the token the platform holds for a cell's registry writer expires, as a Unix timestamp.",
	}, []string{"cell"})
	registryWriterRenewalFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "loop_runtime_registry_writer_token_renewal_failures_total",
		Help: "Renewals of a cell's registry writer token that failed, by cell. The held token stays in use until it expires.",
	}, []string{"cell"})
)

func init() {
	ctrlmetrics.Registry.MustRegister(registryWriterTokenExpiry, registryWriterRenewalFailures)
}

// TokenIssuer asks a cell for a new token of a ServiceAccount, acting as the identity of cfg.
type TokenIssuer interface {
	Issue(ctx context.Context, cfg *rest.Config, namespace, name string, lifetime time.Duration) (string, error)
}

// TokenRequestIssuer issues tokens through the TokenRequest API of the cell.
type TokenRequestIssuer struct{}

// Issue implements TokenIssuer.
func (TokenRequestIssuer) Issue(ctx context.Context, cfg *rest.Config, namespace, name string, lifetime time.Duration) (string, error) {
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return "", err
	}
	seconds := int64(lifetime / time.Second)
	resp, err := cs.CoreV1().ServiceAccounts(namespace).CreateToken(ctx, name,
		&authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &seconds}}, metav1.CreateOptions{})
	if err != nil {
		return "", err
	}
	return resp.Status.Token, nil
}

// CellAwareRegistryWriterFactory reaches each cell that delivers by operator as its registry
// writer, with the kubeconfig its ClusterCredential names in spec.registryWriter.secretRef.
//
// The kubeconfig carries a bound token of the cell's loop-runtime-cell-registry-writer
// ServiceAccount, which the bootstrap issues with RegistryWriterTokenLifetime. Once half of a
// token's lifetime has passed, the factory asks the cell for the next one as the registry
// writer itself (the cell's chart lets the ServiceAccount create tokens of its own name, and
// nothing else may) and writes it back to the Secret, so an operator restart keeps it. A
// failed renewal keeps the held token in use and counts a failure; an expired token reaches
// nothing. The platform's GitOps identity can never issue the writer's token, which keeps
// the two identities apart; the cost is that a leaked writer token can renew itself. To
// revoke every token of a cell's writer, delete and recreate its ServiceAccount on the cell,
// which voids the bound tokens of the old one, then run the bootstrap's post-core phase.
type CellAwareRegistryWriterFactory struct {
	// Mgmt reads the ClusterCredentials and their Secrets and writes a renewed kubeconfig.
	Mgmt client.Client
	// Namespace is the platform namespace, where the credentials and their Secrets live.
	Namespace string
	// Issuer asks a cell for a new token.
	Issuer TokenIssuer
	// Clock tells when a token is due for renewal.
	Clock clock.PassiveClock

	mu    sync.Mutex
	cells map[string]heldWriter
}

// heldWriter is what the factory last used for a cell: the token, the Secret it came from or
// was written to, and the client built with it.
type heldWriter struct {
	secretUID string
	token     string
	claims    tokenClaims
	client    client.Client
}

// NewCellAwareRegistryWriterFactory returns the factory of the operators, reading the
// credentials of namespace through mgmt.
func NewCellAwareRegistryWriterFactory(mgmt client.Client, namespace string) *CellAwareRegistryWriterFactory {
	if namespace == "" {
		namespace = constants.NamespacePlatformSystem
	}
	return &CellAwareRegistryWriterFactory{Mgmt: mgmt, Namespace: namespace, Issuer: TokenRequestIssuer{}, Clock: clock.RealClock{}}
}

// RegistryWriterFor implements RegistryWriterFactory.
func (f *CellAwareRegistryWriterFactory) RegistryWriterFor(ctx context.Context, cellID string) (client.Client, error) {
	cc, err := f.credential(ctx, cellID)
	if err != nil {
		return nil, err
	}
	return f.writerOf(ctx, cc)
}

// Start renews the token of every cell that delivers by operator until ctx ends, so a token is
// renewed even when no environment of its cell reconciles. It implements manager.Runnable.
func (f *CellAwareRegistryWriterFactory) Start(ctx context.Context) error {
	ticker := time.NewTicker(registryWriterRenewInterval)
	defer ticker.Stop()
	for {
		f.RenewAll(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// NeedLeaderElection implements manager.LeaderElectionRunnable: one replica renews.
func (f *CellAwareRegistryWriterFactory) NeedLeaderElection() bool { return true }

// RenewAll renews the tokens due of every cell whose credential names a registry writer. A
// cell that fails is logged and counted; the others go on.
func (f *CellAwareRegistryWriterFactory) RenewAll(ctx context.Context) {
	var list loopruntimev1.ClusterCredentialList
	if err := f.Mgmt.List(ctx, &list, client.InNamespace(f.Namespace)); err != nil {
		log.FromContext(ctx).Error(err, "registry writer renewal: list ClusterCredentials")
		return
	}
	for i := range list.Items {
		cc := &list.Items[i]
		if cc.Spec.RegistryWriter == nil {
			continue
		}
		if _, err := f.writerOf(ctx, cc); err != nil {
			log.FromContext(ctx).Error(err, "registry writer renewal", "cell", cc.Spec.CellID)
		}
	}
}

func (f *CellAwareRegistryWriterFactory) credential(ctx context.Context, cellID string) (*loopruntimev1.ClusterCredential, error) {
	var list loopruntimev1.ClusterCredentialList
	if err := f.Mgmt.List(ctx, &list, client.InNamespace(f.Namespace)); err != nil {
		return nil, fmt.Errorf("registry-writer-factory: list ClusterCredentials: %w", err)
	}
	for i := range list.Items {
		if list.Items[i].Spec.CellID == cellID {
			return &list.Items[i], nil
		}
	}
	return nil, fmt.Errorf("registry-writer-factory: no ClusterCredential found with spec.cellID=%q in namespace %s", cellID, f.Namespace)
}

// writerOf returns the registry writer client of cc's cell, renewing its token when due.
func (f *CellAwareRegistryWriterFactory) writerOf(ctx context.Context, cc *loopruntimev1.ClusterCredential) (client.Client, error) {
	cellID := cc.Spec.CellID
	if cc.Spec.RegistryWriter == nil {
		return nil, fmt.Errorf("registry-writer-factory: cell %q: %w", cellID, ErrNoRegistryWriter)
	}
	// The cell's series of renewal failures starts at 0 as soon as the factory knows the cell,
	// so the alert on them has a series to read before the first failure. A writer cell with no
	// series is one the factory never reached.
	registryWriterRenewalFailures.WithLabelValues(cellID)
	ref := cc.Spec.RegistryWriter.SecretRef
	ns := ref.Namespace
	if ns == "" {
		ns = f.Namespace
	}
	if ns != f.Namespace {
		return nil, fmt.Errorf("registry-writer-factory: ClusterCredential %s/%s for cell %q references Secret %s/%s: %w (%s)",
			cc.Namespace, cc.Name, cellID, ns, ref.Name, ErrKubeconfigSecretOutsidePlatformNamespace, f.Namespace)
	}
	secret := &corev1.Secret{}
	if err := f.Mgmt.Get(ctx, client.ObjectKey{Namespace: ns, Name: ref.Name}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("registry-writer-factory: registry writer Secret %s/%s not found for cell %q", ns, ref.Name, cellID)
		}
		return nil, fmt.Errorf("registry-writer-factory: get registry writer Secret for cell %q: %w", cellID, err)
	}
	raw := secret.Data[kubeconfigKey]
	if len(raw) == 0 {
		return nil, fmt.Errorf("registry-writer-factory: Secret %s/%s has no %q key", ns, ref.Name, kubeconfigKey)
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(raw)
	if err != nil {
		return nil, fmt.Errorf("registry-writer-factory: parse the registry writer kubeconfig of cell %q: %w", cellID, err)
	}
	claims, err := parseTokenClaims(cfg.BearerToken)
	if err != nil {
		return nil, fmt.Errorf("registry-writer-factory: cell %q: %w", cellID, err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cells == nil {
		f.cells = map[string]heldWriter{}
	}
	held, ok := f.cells[cellID]
	// The Secret is read through a cache that can lag behind the factory's own write: a token
	// the factory holds for the same Secret and that outlives the one read is the newer one.
	if ok && held.secretUID == string(secret.UID) && held.claims.expiry.After(claims.expiry) {
		cfg.BearerToken, claims = held.token, held.claims
	} else {
		held = heldWriter{}
	}

	now := f.Clock.Now()
	if !now.Before(claims.expiry) {
		registryWriterTokenExpiry.WithLabelValues(cellID).Set(float64(claims.expiry.Unix()))
		return nil, fmt.Errorf("registry-writer-factory: cell %q: %w at %s", cellID, ErrRegistryWriterTokenExpired, claims.expiry.UTC().Format(time.RFC3339))
	}
	if !now.Before(claims.renewAt()) {
		if renewed, renewedClaims, err := f.renew(ctx, cellID, secret, raw, cfg, claims); err != nil {
			registryWriterRenewalFailures.WithLabelValues(cellID).Inc()
			log.FromContext(ctx).Error(err, "renew the registry writer token; the held one stays in use",
				"cell", cellID, "expires", claims.expiry.UTC().Format(time.RFC3339))
		} else {
			cfg.BearerToken, claims = renewed, renewedClaims
			held = heldWriter{}
		}
	}
	registryWriterTokenExpiry.WithLabelValues(cellID).Set(float64(claims.expiry.Unix()))

	if held.client != nil && held.token == cfg.BearerToken {
		return held.client, nil
	}
	c, err := client.New(cfg, client.Options{Scheme: f.Mgmt.Scheme()})
	if err != nil {
		return nil, fmt.Errorf("registry-writer-factory: build client for cell %q: %w", cellID, err)
	}
	f.cells[cellID] = heldWriter{secretUID: string(secret.UID), token: cfg.BearerToken, claims: claims, client: c}
	return c, nil
}

// renew asks the cell, as the registry writer, for the next token and writes it to the Secret.
// A token issued but not written is still returned: the cell accepts it, and the Secret keeps
// the older one, still valid, for a restart.
func (f *CellAwareRegistryWriterFactory) renew(ctx context.Context, cellID string, secret *corev1.Secret, raw []byte, cfg *rest.Config, claims tokenClaims) (string, tokenClaims, error) {
	token, err := f.Issuer.Issue(ctx, cfg, claims.namespace, claims.name, RegistryWriterTokenLifetime)
	if err != nil {
		return "", tokenClaims{}, fmt.Errorf("issue a token of %s/%s: %w", claims.namespace, claims.name, err)
	}
	next, err := parseTokenClaims(token)
	if err != nil {
		return "", tokenClaims{}, fmt.Errorf("the issued token: %w", err)
	}
	if next.namespace != claims.namespace || next.name != claims.name {
		return "", tokenClaims{}, fmt.Errorf("the cell issued a token of %s/%s for %s/%s", next.namespace, next.name, claims.namespace, claims.name)
	}
	kubeconfig, err := withToken(raw, token)
	if err != nil {
		return "", tokenClaims{}, err
	}
	updated := secret.DeepCopy()
	updated.Data[kubeconfigKey] = kubeconfig
	if err := f.Mgmt.Update(ctx, updated); err != nil {
		registryWriterRenewalFailures.WithLabelValues(cellID).Inc()
		log.FromContext(ctx).Error(err, "write the renewed registry writer token; the Secret keeps the older one", "cell", cellID)
	}
	return token, next, nil
}

// withToken returns kubeconfig with every user's token replaced by token.
func withToken(kubeconfig []byte, token string) ([]byte, error) {
	cfg, err := clientcmd.Load(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("parse the registry writer kubeconfig: %w", err)
	}
	if len(cfg.AuthInfos) == 0 {
		return nil, fmt.Errorf("the registry writer kubeconfig has no user")
	}
	for _, user := range cfg.AuthInfos {
		user.Token = token
	}
	return clientcmd.Write(*cfg)
}

// tokenClaims is what the factory reads of a bound ServiceAccount token: its lifetime and its
// ServiceAccount. The cell verifies the token; the factory only schedules its renewal.
type tokenClaims struct {
	issued, expiry  time.Time
	namespace, name string
}

// renewAt is the half of the token's lifetime.
func (c tokenClaims) renewAt() time.Time { return c.issued.Add(c.expiry.Sub(c.issued) / 2) }

func parseTokenClaims(token string) (tokenClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return tokenClaims{}, fmt.Errorf("%w: not a JWT", ErrRegistryWriterToken)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return tokenClaims{}, fmt.Errorf("%w: payload: %v", ErrRegistryWriterToken, err)
	}
	var body struct {
		Issued  int64  `json:"iat"`
		Expiry  int64  `json:"exp"`
		Subject string `json:"sub"`
	}
	if err := json.Unmarshal(payload, &body); err != nil {
		return tokenClaims{}, fmt.Errorf("%w: payload: %v", ErrRegistryWriterToken, err)
	}
	sa, ok := strings.CutPrefix(body.Subject, "system:serviceaccount:")
	namespace, name, found := strings.Cut(sa, ":")
	if !ok || !found || namespace == "" || name == "" {
		return tokenClaims{}, fmt.Errorf("%w: subject %q is not a ServiceAccount", ErrRegistryWriterToken, body.Subject)
	}
	if body.Issued == 0 || body.Expiry <= body.Issued {
		return tokenClaims{}, fmt.Errorf("%w: no bounded lifetime (iat %d, exp %d)", ErrRegistryWriterToken, body.Issued, body.Expiry)
	}
	return tokenClaims{issued: time.Unix(body.Issued, 0), expiry: time.Unix(body.Expiry, 0), namespace: namespace, name: name}, nil
}
