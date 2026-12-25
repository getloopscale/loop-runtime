// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argocd

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/golang-jwt/jwt/v5"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/getloopscale/loop-runtime/api/internal/k8s"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
)

// KubeMintingTokenProvider is a self-healing ArgoCD token provider:
//
//  1. Reads the current token from a K8s Secret (default: loop-runtime-api-tokens.argocd-token).
//  2. Inspects the token's JWT exp claim and refreshes proactively when
//     the token has < ProactiveRefreshThreshold time until expiry.
//  3. On reactive auth-failure signal, re-mints the token immediately.
//  4. Mints new tokens via ArgoCD's POST /api/v1/account/{account}/token
//     using credentials from a separate Secret (default:
//     argocd-refresh-credentials with keys argocd-username + argocd-password
//     OR argocd-account + argocd-account-token).
//  5. Persists the new token back to the same K8s Secret, which the install
//     writes (the provider never creates it), AND updates the
//     in-memory atomic value used by SyncClient on its hot path.
//  6. Exposes Prometheus metrics:
//     loop_runtime_argocd_token_age_seconds        — gauge, sec since last mint
//     loop_runtime_argocd_token_refreshes_total    — counter, labels: trigger,
//     outcome ∈ {success,error}
//
// Goroutine model: a single background loop ticks every PollInterval and
// performs the proactive check; reactive refreshes flow through a 1-buffered
// channel so concurrent OnAuthFailure() calls coalesce into one mint cycle
// (single-flight). All public state reads are lock-free (atomic.Value).
//
// FAANG-grade requirements driven by 2026-04-30 NEW-15: ArgoCD admin session
// tokens expire after 24h; loop-runtime-api had no automatic refresh path so a
// single 24h+ uptime window broke project delete + every post-deploy sync
// silently. This provider eliminates the operational burden of manual
// `task k3d:heal` H11 by self-healing in-process.
type KubeMintingTokenProvider struct {
	cfg KubeMintingConfig
	log *slog.Logger

	token       atomic.Value // string
	tokenIssued atomic.Int64 // unix seconds; 0 means "unknown"
	refreshMu   sync.Mutex   // serializes mint operations (single-flight)
	refreshSig  chan struct{}
	stopCh      chan struct{}
	httpClient  *http.Client
	stopOnce    sync.Once

	// Sprint B T4.1 (plan 2026-06-01-p2-interface-contracts-robustness,
	// ADR D5): block-on-first-mint signal. Pre-T4.1, Token() returned
	// the empty cached value when called before the background goroutine
	// minted its first token — every caller (sync_client.go, convergence
	// loop) immediately hit a cascade of 401s during the 5-30s startup
	// window. With firstMint, Token() blocks (bounded 30s) until the
	// first successful mint closes the channel.
	//
	// EC-10 (plan v1.1): initialized in NewKubeMintingTokenProvider, NOT
	// lazily in Start(). This prevents nil-channel panic if Token() is
	// called before Start() (some unit-test patterns do exactly that).
	//
	// firstMintOnce ensures the channel is closed exactly once even
	// though mintAndPersist can be invoked from multiple paths
	// (startup, ticker, Refresh, OnAuthFailure).
	firstMint     chan struct{}
	firstMintOnce sync.Once
	// firstMintTimeout bounds how long Token() blocks waiting for the
	// first mint. 30s mirrors the order-of-magnitude time for ArgoCD
	// pod readiness in cleanroom-fresh setups; anything past this is a
	// config / connectivity issue worth surfacing rather than masking.
	// Per-provider field (not package-level) so tests can shorten it
	// without racing on a global.
	firstMintTimeout time.Duration
}

// defaultFirstMintTimeout is the production-default token-block timeout.
const defaultFirstMintTimeout = 30 * time.Second

// KubeMintingConfig wires the dependencies for KubeMintingTokenProvider.
type KubeMintingConfig struct {
	// ArgoCDBaseURL — used to mint new tokens. Required.
	// e.g. http://argocd-server.argocd.svc.cluster.local:80
	ArgoCDBaseURL string

	// AccountName — ArgoCD account whose token is minted. Default: "loop-runtime-api".
	// Must have apiKey capability configured in argocd-cm.
	AccountName string

	// Insecure — skip TLS verification when minting (local k3d only).
	Insecure bool

	// HTTPClient — optional shared client. When nil, one is created with the
	// Insecure flag honored. Timeout is forced to 15s to keep the goroutine
	// from blocking the metrics gauge update on a hung ArgoCD.
	HTTPClient *http.Client

	// KubeClient — used to read refresh credentials Secret + write the
	// minted token back to the storage Secret. Required.
	KubeClient kubernetes.Interface

	// Namespace where both Secrets live. Default: "loop-runtime-system".
	Namespace string

	// TokenSecretName — Secret holding the active token. Default:
	// "loop-runtime-api-tokens". Updated in place on every mint.
	TokenSecretName string

	// TokenSecretKey — data key in TokenSecretName. Default: "argocd-token".
	TokenSecretKey string

	// CredsSecretName — Secret holding the refresh credentials.
	// Default: "argocd-refresh-credentials". Looked up keys (in order):
	//   "argocd-username" + "argocd-password"     — admin login flow
	//   "argocd-account-token" (already-minted   — fallback bootstrap value
	//                          static apiKey)
	CredsSecretName string

	// ProactiveRefreshThreshold — refresh proactively when exp - now is below
	// this. Default: 6h. Tokens with exp=0 (apiKey accounts) have no proactive
	// refresh; only reactive on auth failure.
	ProactiveRefreshThreshold time.Duration

	// PollInterval — proactive check cadence. Default: 5min.
	PollInterval time.Duration

	// Logger — slog logger; defaults to slog.Default().
	Logger *slog.Logger
}

// NewKubeMintingTokenProvider constructs a provider and seeds the in-memory
// token from the storage Secret. It does NOT mint on construction; the
// caller must invoke Start(ctx) to begin the polling loop. If the token in
// the Secret is invalid (expired or empty), Start will mint immediately.
// A storage Secret that does not exist is ErrTokenSecretMissing: the install
// writes it, and the provider never creates it.
func NewKubeMintingTokenProvider(cfg KubeMintingConfig) (*KubeMintingTokenProvider, error) {
	// Audit gap M02 #13 fix: typed LoopRuntimeError for constructor validation.
	if cfg.ArgoCDBaseURL == "" {
		return nil, loopruntimeerrors.ErrMissingField.Wrap("argocd: ArgoCDBaseURL required")
	}
	if cfg.KubeClient == nil {
		return nil, loopruntimeerrors.ErrMissingField.Wrap("argocd: KubeClient required")
	}
	if cfg.AccountName == "" {
		cfg.AccountName = "loop-runtime-api"
	}
	if cfg.Namespace == "" {
		cfg.Namespace = k8s.ControlPlaneNamespace
	}
	if cfg.TokenSecretName == "" {
		cfg.TokenSecretName = "loop-runtime-api-tokens"
	}
	if cfg.TokenSecretKey == "" {
		cfg.TokenSecretKey = "argocd-token"
	}
	if cfg.CredsSecretName == "" {
		cfg.CredsSecretName = "argocd-refresh-credentials"
	}
	if cfg.ProactiveRefreshThreshold <= 0 {
		cfg.ProactiveRefreshThreshold = 6 * time.Hour
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 5 * time.Minute
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: cfg.Insecure}, //nolint:gosec // local k3d only
			},
		}
	}

	p := &KubeMintingTokenProvider{
		cfg:              cfg,
		log:              cfg.Logger.With("component", "argocd-token-provider"),
		refreshSig:       make(chan struct{}, 1),
		stopCh:           make(chan struct{}),
		firstMint:        make(chan struct{}),
		firstMintTimeout: defaultFirstMintTimeout,
		httpClient:       httpClient,
	}

	// Seed from the storage Secret. An empty token is non-fatal: Start() mints
	// on the first tick. A missing Secret is fatal: no mint could be kept.
	seeded, issuedAt, err := p.readSecretToken(context.Background())
	if errors.Is(err, ErrTokenSecretMissing) {
		return nil, err
	}
	if err == nil && seeded != "" {
		p.token.Store(seeded)
		p.tokenIssued.Store(issuedAt)
		updateAgeMetric(issuedAt)
		p.log.Info("seeded argocd token from K8s Secret",
			"secret", cfg.TokenSecretName, "issued_at_unix", issuedAt)
		// Sprint B T4.1 (ADR D5): a seeded token already provides a
		// valid Bearer for callers — close firstMint so Token() callers
		// during startup don't block waiting for a redundant fresh mint.
		// firstMintOnce is idempotent with mintAndPersist's close call,
		// so a future mint won't double-close.
		p.firstMintOnce.Do(func() { close(p.firstMint) })
	}

	return p, nil
}

// loadCachedToken returns the current cached token without blocking.
// Internal helper used by the background mint loop (checkAndMaybeRefresh,
// mintAndPersist double-check) to inspect cache state WITHOUT triggering
// the block-on-first-mint slow path — calling p.Token() from inside the
// mint goroutine would deadlock (the goroutine would wait for firstMint
// to close, but firstMint only closes after this very goroutine completes
// the first mint).
//
// External callers MUST use Token() to get the block-on-first-mint
// guarantee.
func (p *KubeMintingTokenProvider) loadCachedToken() string {
	v := p.token.Load()
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// Token returns the current cached token (lock-free atomic read).
//
// Sprint B T4.1 (ADR D5): on the FIRST call before the background mint
// goroutine has completed, Token() blocks for up to firstMintTimeout
// waiting for the firstMint channel to close (signaled inside
// mintAndPersist after a successful mint via firstMintOnce). Subsequent
// calls return immediately (closed channels never block on receive).
//
// On timeout (mint failed N times OR ArgoCD pod not Ready in 30s), the
// method returns ErrFirstMintTimedOut and logs ERROR; a provider stopped
// before its first mint returns ErrTokenProviderStopped. Callers get
// either a valid token OR an error — never an empty Bearer.
//
// If the seed Secret in the constructor populated p.token with a valid
// token, the fast-path skips the channel entirely (token already
// available). This preserves restart performance on healthy systems.
//
// INTERNAL CALLERS: do NOT call Token() from inside the mint goroutine
// (checkAndMaybeRefresh, mintAndPersist) — it would self-deadlock.
// Use loadCachedToken() instead.
func (p *KubeMintingTokenProvider) Token() (string, error) {
	// Fast path: token already loaded (either seeded from Secret in
	// constructor OR a previous mint completed). Avoid touching the
	// channel — closed channels still incur a select cost.
	if s := p.loadCachedToken(); s != "" {
		return s, nil
	}

	// Slow path: block until first mint or timeout.
	select {
	case <-p.firstMint:
		// First mint completed (success). Re-read the atomic value.
		return p.loadCachedToken(), nil
	case <-p.stopCh:
		return "", ErrTokenProviderStopped
	case <-time.After(p.firstMintTimeout):
		// Timed out waiting for first mint. Log loudly so operators
		// see the failure rather than guessing why callers fail.
		p.log.Error("kube_minting_token_provider: first mint timed out",
			"timeout", p.firstMintTimeout,
			"hint", "ArgoCD pod likely not Ready OR credentials Secret missing — check argocd-server pod + argocd-credentials secret")
		return "", fmt.Errorf("%w after %s", ErrFirstMintTimedOut, p.firstMintTimeout)
	}
}

// ErrTokenProviderStopped is returned by Token when the provider stopped
// before it ever minted a token.
var ErrTokenProviderStopped = errors.New("argocd token provider stopped before the first token was minted")

// ErrFirstMintTimedOut is returned by Token when no token was minted within
// the first-mint timeout.
var ErrFirstMintTimedOut = errors.New("argocd token: first mint timed out")

// Refresh implements TokenProvider.Refresh — synchronous mint + persist.
// Single-flight: concurrent callers wait for the in-flight mint to finish.
// Used by the SyncClient retry path on auth failure.
func (p *KubeMintingTokenProvider) Refresh() error {
	return p.mintAndPersist(context.Background(), "manual")
}

// OnAuthFailure signals the background loop that the current token failed
// authentication and a fresh mint is required. Non-blocking: if a refresh
// is already queued, this is a no-op (the in-flight one will satisfy us).
func (p *KubeMintingTokenProvider) OnAuthFailure() {
	select {
	case p.refreshSig <- struct{}{}:
	default:
		// already queued
	}
}

// Start begins the background polling + reactive refresh loop. Returns
// when ctx is cancelled OR Stop() is called. Must be invoked exactly once.
func (p *KubeMintingTokenProvider) Start(ctx context.Context) {
	go p.run(ctx)
}

func (p *KubeMintingTokenProvider) run(ctx context.Context) {
	ticker := time.NewTicker(p.cfg.PollInterval)
	defer ticker.Stop()

	// First check happens immediately so an empty/expired seed is handled
	// at startup without waiting for the first tick.
	p.checkAndMaybeRefresh(ctx, "startup")

	for {
		select {
		case <-ctx.Done():
			return
		case <-p.stopCh:
			return
		case <-ticker.C:
			p.checkAndMaybeRefresh(ctx, "proactive")
		case <-p.refreshSig:
			if err := p.mintAndPersist(ctx, "auth_failure"); err != nil {
				p.log.Error("reactive token refresh failed", "error", err)
			}
		}
	}
}

// Stop ends the background loop. Idempotent.
func (p *KubeMintingTokenProvider) Stop() {
	p.stopOnce.Do(func() { close(p.stopCh) })
}

// checkAndMaybeRefresh inspects the JWT exp; mints if expired or near expiry.
func (p *KubeMintingTokenProvider) checkAndMaybeRefresh(ctx context.Context, trigger string) {
	// IMPORTANT (Sprint B T4.1): we are inside the mint goroutine; using
	// p.Token() would self-deadlock (Token blocks on firstMint which only
	// closes after this very function's mintAndPersist call succeeds).
	tok := p.loadCachedToken()
	if tok == "" {
		// No token yet. The argocd-token seed may have written one since the last tick
		// (pre-core creates the Secret empty before the API starts, #1402): adopt it, with
		// no restart and no mint.
		if p.adoptSecretToken(ctx) {
			return
		}
		if err := p.mintAndPersist(ctx, trigger+"_empty"); err != nil {
			if errors.Is(err, ErrTokenSecretMissing) {
				p.log.Error("bootstrap token mint failed", "error", err)
				return
			}
			p.log.Warn("argocd token Secret present but empty, waiting for the argocd-token seed",
				"secret", p.cfg.Namespace+"/"+p.cfg.TokenSecretName, "mint_error", err)
		}
		return
	}
	exp := jwtExp(tok)
	if exp == 0 {
		// No exp claim → non-expiring (apiKey-style); just refresh metric.
		updateAgeMetric(p.tokenIssued.Load())
		return
	}
	now := time.Now().Unix()
	remaining := time.Duration(exp-now) * time.Second
	if remaining < p.cfg.ProactiveRefreshThreshold {
		p.log.Info("argocd token nearing expiry, refreshing proactively",
			"remaining_seconds", int(remaining.Seconds()),
			"threshold_seconds", int(p.cfg.ProactiveRefreshThreshold.Seconds()))
		if err := p.mintAndPersist(ctx, trigger); err != nil {
			p.log.Error("proactive token refresh failed", "error", err)
		}
		return
	}
	updateAgeMetric(p.tokenIssued.Load())
}

// mintAndPersist mints a new token via the ArgoCD API and stores it in:
//  1. the K8s Secret cfg.TokenSecretName (data[cfg.TokenSecretKey])
//  2. the in-memory atomic.Value
//
// Single-flight via refreshMu — concurrent callers serialize.
func (p *KubeMintingTokenProvider) mintAndPersist(ctx context.Context, trigger string) error {
	p.refreshMu.Lock()
	defer p.refreshMu.Unlock()

	// Double-check after acquiring the lock: another goroutine may have
	// already minted while we were waiting.
	// Sprint B T4.1: use loadCachedToken (NOT Token) — we're inside the
	// mint path; Token would self-deadlock waiting for firstMint.
	if cur := p.loadCachedToken(); cur != "" && jwtIsValid(cur, p.cfg.ProactiveRefreshThreshold) {
		// Skip — refreshed by a concurrent caller while we waited.
		metrics.ArgoCDTokenRefreshesTotal.WithLabelValues(trigger, "skipped").Inc()
		// EC-side-effect: even if we skipped the mint (because another
		// caller already minted), the cached token is valid — close
		// firstMint so any external Token() callers blocked in the
		// slow path can proceed. firstMintOnce makes this idempotent.
		p.firstMintOnce.Do(func() { close(p.firstMint) })
		return nil
	}

	// A token ArgoCD mints is only worth asking for if it can be kept.
	if _, _, err := p.readSecretToken(ctx); err != nil {
		metrics.ArgoCDTokenRefreshesTotal.WithLabelValues(trigger, "error").Inc()
		return fmt.Errorf("read the token Secret: %w", err)
	}

	creds, err := p.readCredentials(ctx)
	if err != nil {
		metrics.ArgoCDTokenRefreshesTotal.WithLabelValues(trigger, "error").Inc()
		return fmt.Errorf("read refresh credentials: %w", err)
	}

	newToken, err := p.mintToken(ctx, creds)
	if err != nil {
		metrics.ArgoCDTokenRefreshesTotal.WithLabelValues(trigger, "error").Inc()
		return fmt.Errorf("mint argocd token: %w", err)
	}
	if newToken == "" {
		metrics.ArgoCDTokenRefreshesTotal.WithLabelValues(trigger, "error").Inc()
		// Audit gap M02 #13 fix: typed LoopRuntimeError so this surfaces with a
		// stable code in token-refresh failure metrics + audit logs.
		return loopruntimeerrors.ErrInternalError.Wrap("argocd minted empty token")
	}

	if err := p.writeSecretToken(ctx, newToken); err != nil {
		metrics.ArgoCDTokenRefreshesTotal.WithLabelValues(trigger, "error").Inc()
		return fmt.Errorf("persist token to Secret: %w", err)
	}

	now := time.Now().Unix()
	p.token.Store(newToken)
	p.tokenIssued.Store(now)
	updateAgeMetric(now)
	metrics.ArgoCDTokenRefreshesTotal.WithLabelValues(trigger, "success").Inc()
	p.log.Info("argocd token refreshed",
		"trigger", trigger,
		"prefix", safePrefix(newToken),
		"persisted_to_secret", p.cfg.TokenSecretName)
	// Sprint B T4.1 (ADR D5): signal that the first mint completed so
	// any Token() callers blocked in the slow path can proceed.
	// firstMintOnce ensures close is called at most once across all
	// mint paths (startup, ticker, OnAuthFailure refresh).
	p.firstMintOnce.Do(func() { close(p.firstMint) })
	return nil
}

type refreshCreds struct {
	username    string
	password    string
	bearerToken string // pre-existing apiKey token used to mint a new one
}

func (p *KubeMintingTokenProvider) readCredentials(ctx context.Context) (refreshCreds, error) {
	sec, err := p.cfg.KubeClient.CoreV1().Secrets(p.cfg.Namespace).Get(
		ctx, p.cfg.CredsSecretName, metav1.GetOptions{},
	)
	if err != nil {
		return refreshCreds{}, fmt.Errorf("get %s/%s: %w",
			p.cfg.Namespace, p.cfg.CredsSecretName, err)
	}
	creds := refreshCreds{
		username:    string(sec.Data["argocd-username"]),
		password:    string(sec.Data["argocd-password"]),
		bearerToken: string(sec.Data["argocd-account-token"]),
	}
	if creds.bearerToken == "" && (creds.username == "" || creds.password == "") {
		return refreshCreds{}, fmt.Errorf("secret %s missing both bearer token and user/password",
			p.cfg.CredsSecretName)
	}
	return creds, nil
}

// mintToken obtains a session token via either:
//
//	(a) admin /api/v1/session login with username+password, OR
//	(b) reusing a pre-existing apiKey bearer token directly,
//
// and then exchanges that for a new loop-runtime-api account token via
// /api/v1/account/{AccountName}/token.
func (p *KubeMintingTokenProvider) mintToken(ctx context.Context, creds refreshCreds) (string, error) {
	bearer := creds.bearerToken
	if bearer == "" {
		// Username/password → session token
		sess, err := p.argocdLogin(ctx, creds.username, creds.password)
		if err != nil {
			return "", fmt.Errorf("argocd login: %w", err)
		}
		bearer = sess
	}

	url := fmt.Sprintf("%s/api/v1/account/%s/token", p.cfg.ArgoCDBaseURL, p.cfg.AccountName)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader("{}"))
	if err != nil {
		return "", fmt.Errorf("build mint request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("call mint endpoint: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := readSnippet(resp)
		return "", fmt.Errorf("mint http %d: %s", resp.StatusCode, body)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("decode mint response: %w", err)
	}
	return strings.TrimSpace(out.Token), nil
}

func (p *KubeMintingTokenProvider) argocdLogin(ctx context.Context, user, pass string) (string, error) {
	url := p.cfg.ArgoCDBaseURL + "/api/v1/session"
	// ArgoCD's session endpoint takes the credentials in the request body; a
	// map keeps them out of a named struct type that could be logged or reused.
	body, err := json.Marshal(map[string]string{"username": user, "password": pass})
	if err != nil {
		return "", fmt.Errorf("encode login: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := readSnippet(resp)
		return "", fmt.Errorf("login http %d: %s", resp.StatusCode, snippet)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.Token), nil
}

// readSecretToken returns (token, issuedAtUnix, error). issuedAt is taken
// from the token's iat JWT claim; 0 if the claim is missing.
func (p *KubeMintingTokenProvider) readSecretToken(ctx context.Context) (string, int64, error) {
	sec, err := p.cfg.KubeClient.CoreV1().Secrets(p.cfg.Namespace).Get(
		ctx, p.cfg.TokenSecretName, metav1.GetOptions{},
	)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return "", 0, p.tokenSecretMissing()
		}
		return "", 0, err
	}
	tok := strings.TrimSpace(string(sec.Data[p.cfg.TokenSecretKey]))
	return tok, jwtIat(tok), nil
}

// ErrTokenSecretMissing is returned when the token Secret does not exist. The install writes
// it (the argocd-token seed); the API may only get and update it by name, and never creates
// Secrets (#1402).
var ErrTokenSecretMissing = errors.New("argocd token Secret does not exist")

// adoptSecretToken takes the token the Secret holds when it is still valid, and reports
// whether it did.
func (p *KubeMintingTokenProvider) adoptSecretToken(ctx context.Context) bool {
	tok, issuedAt, err := p.readSecretToken(ctx)
	if err != nil || tok == "" || !jwtIsValid(tok, p.cfg.ProactiveRefreshThreshold) {
		return false
	}
	p.token.Store(tok)
	p.tokenIssued.Store(issuedAt)
	updateAgeMetric(issuedAt)
	p.firstMintOnce.Do(func() { close(p.firstMint) })
	p.log.Info("adopted the argocd token the seed wrote", "secret", p.cfg.Namespace+"/"+p.cfg.TokenSecretName)
	return true
}

// ErrTokenNotSeeded is the check's answer while the token Secret exists but holds no token:
// pre-core created it empty, and the argocd-token seed has not written it yet (#1402).
var ErrTokenNotSeeded = errors.New("argocd token Secret present but empty, waiting for the argocd-token seed")

// Name is the dependency's name in the deep health and on the deploy routes.
func (p *KubeMintingTokenProvider) Name() string { return "argocd-token" }

// Check reports whether the provider holds a token.
func (p *KubeMintingTokenProvider) Check(context.Context) error {
	if p.loadCachedToken() == "" {
		return fmt.Errorf("%w: %s/%s", ErrTokenNotSeeded, p.cfg.Namespace, p.cfg.TokenSecretName)
	}
	return nil
}

func (p *KubeMintingTokenProvider) tokenSecretMissing() error {
	return fmt.Errorf("%w: %s/%s", ErrTokenSecretMissing, p.cfg.Namespace, p.cfg.TokenSecretName)
}

// writeSecretToken updates the token Secret in place. It never creates it.
func (p *KubeMintingTokenProvider) writeSecretToken(ctx context.Context, token string) error {
	sec, err := p.cfg.KubeClient.CoreV1().Secrets(p.cfg.Namespace).Get(
		ctx, p.cfg.TokenSecretName, metav1.GetOptions{},
	)
	if k8serrors.IsNotFound(err) {
		return p.tokenSecretMissing()
	}
	if err != nil {
		return err
	}
	if sec.Data == nil {
		sec.Data = map[string][]byte{}
	}
	sec.Data[p.cfg.TokenSecretKey] = []byte(token)
	_, err = p.cfg.KubeClient.CoreV1().Secrets(p.cfg.Namespace).Update(
		ctx, sec, metav1.UpdateOptions{},
	)
	if k8serrors.IsNotFound(err) {
		return p.tokenSecretMissing()
	}
	return err
}

// updateAgeMetric refreshes loop_runtime_argocd_token_age_seconds.
// issuedAt = 0 → age unknown; the metric is set to NaN-substitute -1
// (matches Prometheus convention "stale" handled by alerts).
func updateAgeMetric(issuedAt int64) {
	if issuedAt <= 0 {
		metrics.ArgoCDTokenAgeSeconds.Set(-1)
		return
	}
	metrics.ArgoCDTokenAgeSeconds.Set(float64(time.Now().Unix() - issuedAt))
}

// jwtExp returns the token's exp claim, or 0 when the token carries none or
// cannot be parsed.
func jwtExp(token string) int64 { return unverifiedClaims(token).exp }

// jwtIat returns the token's iat (issued-at) claim, or 0.
func jwtIat(token string) int64 { return unverifiedClaims(token).iat }

type timeClaims struct{ exp, iat int64 }

// unverifiedClaims reads exp and iat without verifying the signature: the
// token came from ArgoCD itself, and only its lifetime is needed here.
func unverifiedClaims(token string) timeClaims {
	var claims jwt.RegisteredClaims
	if _, _, err := jwt.NewParser(jwt.WithPaddingAllowed()).ParseUnverified(token, &claims); err != nil {
		return timeClaims{}
	}
	var tc timeClaims
	if claims.ExpiresAt != nil {
		tc.exp = claims.ExpiresAt.Unix()
	}
	if claims.IssuedAt != nil {
		tc.iat = claims.IssuedAt.Unix()
	}
	return tc
}

// jwtIsValid returns true when the token has either exp=0 (non-expiring) OR
// exp - now > threshold. Used by the single-flight double-check guard.
func jwtIsValid(token string, threshold time.Duration) bool {
	exp := jwtExp(token)
	if exp == 0 {
		return true
	}
	return time.Until(time.Unix(exp, 0)) > threshold
}

// readSnippet drains up to 256 bytes from a response body for error messages.
func readSnippet(resp *http.Response) (string, error) {
	buf := make([]byte, 256)
	n, _ := resp.Body.Read(buf)
	return strings.TrimSpace(string(buf[:n])), nil
}
