// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package auth

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/getloopscale/contracts/serviceauth"
)

// serviceAuthSignaturePresent counts how often each request carried the
// X-Loop-Runtime-Signature header — drives the Phase 1 → Phase 2 cutover gate
// (operator waits for 100% present over 7 consecutive days per Q3).
var serviceAuthSignaturePresent = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "loop_runtime_service_auth_signature_present_total",
	Help: "Service-auth requests broken down by whether X-Loop-Runtime-Signature was present. Drives Phase 1 → Phase 2 cutover gate (7-day soak at 100% present rate per ADR 2026-05-13-service-auth-ed25519-adoption Q3).",
}, []string{"outcome"}) // outcome = present | absent

// serviceAuthSignatureRejected counts signed-request rejections by
// reason, so an operator can distinguish replay attacks (timestamp +
// nonce) from forgeries (invalid sig) in the dashboards.
var serviceAuthSignatureRejected = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "loop_runtime_service_auth_signature_rejected_total",
	Help: "Service-auth signed-request rejections by reason: invalid_signature, replay_window, replay_nonce, no_trusted_keys, malformed_input, unknown_signer, unreadable_body, signature_v1_refused.",
}, []string{"reason"})

// serviceAuthNonceStoreErrors counts the signed requests refused because the shared nonce
// store could not say whether their nonce was used (#579). It is apart from the
// rejections above: the request is valid and the platform is what failed.
var serviceAuthNonceStoreErrors = promauto.NewCounter(prometheus.CounterOpts{
	Name: "loop_runtime_service_auth_nonce_store_errors_total",
	Help: "Signed service-auth requests refused with 503 because the shared nonce store did not answer.",
})

// serviceAuthSignatureVersion counts signed service requests by the payload version
// they carry and the service they name, before verification, so the cutover from v1 to
// v2 (#400) and from the shared key to per-service keys (#399) can be measured the way
// signature presence is. The signer label is a configured service name or "unknown", so
// a caller cannot grow the label set.
var serviceAuthSignatureVersion = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "loop_runtime_service_auth_signature_version_total",
	Help: "Signed service-auth requests by signature payload version (1 or 2) and signer (a configured service, loop-console for v1, or unknown). Drives the v1 to v2 cutover gate before LOOP_RUNTIME_SERVICE_AUTH_REQUIRE_SIGNATURE_V2 is set.",
}, []string{"version", "signer"})

// signatureRejectReason classifies a rejection so the audit log and
// the Prometheus counter agree on terminology. Single source of truth
// for the strings the dashboards depend on.
type signatureRejectReason string

const (
	rejectInvalidSig     signatureRejectReason = "invalid_signature"
	rejectStaleTimestamp signatureRejectReason = "replay_window"
	rejectReplayNonce    signatureRejectReason = "replay_nonce"
	rejectNoTrustedKeys  signatureRejectReason = "no_trusted_keys"
	rejectMalformedInput signatureRejectReason = "malformed_input"
	// rejectUnknownSigner: a v2 request names a service the API holds no key for.
	rejectUnknownSigner signatureRejectReason = "unknown_signer"
	// rejectUnreadableBody: the body could not be read for its digest, or is larger
	// than the digest limit without a declared length.
	rejectUnreadableBody signatureRejectReason = "unreadable_body"
	// rejectV1Refused: a v1 signature while RequireSignatureV2 is set.
	rejectV1Refused signatureRejectReason = "signature_v1_refused"
	// rejectNonceStoreUnavailable: the signature is valid, and the nonce store could not
	// say whether the nonce was used before.
	rejectNonceStoreUnavailable signatureRejectReason = "nonce_store_unavailable"
)

// Every reason starts at zero: Prometheus does not count the first increment of a series
// it has never seen, so the first rejections would not reach the critical alerts on them.
func init() {
	for _, reason := range []signatureRejectReason{
		rejectInvalidSig,
		rejectStaleTimestamp,
		rejectReplayNonce,
		rejectNoTrustedKeys,
		rejectMalformedInput,
		rejectUnknownSigner,
		rejectUnreadableBody,
		rejectV1Refused,
	} {
		serviceAuthSignatureRejected.WithLabelValues(string(reason))
	}
	for _, outcome := range []string{"present", "absent"} {
		serviceAuthSignaturePresent.WithLabelValues(outcome)
	}
}

// legacySigner is the service a v1 signature is attributed to. v1 carries no signer, and
// before per-service keys (#399) the only v1 key was loop-console's, so v1 verifies
// against loop-console's keys alone.
const legacySigner = "loop-console"

// signatureResult is what verifying a signed service request established.
type signatureResult struct {
	ok      bool
	reason  signatureRejectReason
	version int
	// signer is the service whose key verified the signature.
	signer string
	// err is why the nonce store did not answer, with rejectNonceStoreUnavailable.
	err error
}

// verifyServiceAuthSignature checks the signature headers of a service request. A request
// with X-Loop-Runtime-Signature-Version: 2 is verified as v2 against the keys of the
// service X-Loop-Runtime-Signer names, over the query, the client header and the body as
// well; any other request as v1 against loop-console's keys. Every gate must pass: the
// version, the timestamp window, the signature, then the nonce claim.
//
// The presence-vs-absence decision is made by the CALLER (auth middleware)
// — this function only runs when all three signature headers are present.
func (a *Authenticator) verifyServiceAuthSignature(r *http.Request, userID, tenantID string) signatureResult {
	version := 1
	switch v := r.Header.Get(serviceauth.SignatureVersionHeader); v {
	case "":
	case serviceauth.SignatureVersion2:
		version = 2
	default:
		serviceAuthSignatureVersion.WithLabelValues("unknown", "unknown").Inc()
		return signatureResult{reason: rejectMalformedInput}
	}
	signer := legacySigner
	if version == 2 {
		signer = r.Header.Get(serviceauth.SignerHeader)
	}
	keys, known := a.signerKeys[signer]
	metricSigner := signer
	if !known {
		metricSigner = "unknown"
	}
	serviceAuthSignatureVersion.WithLabelValues(strconv.Itoa(version), metricSigner).Inc()
	fail := func(reason signatureRejectReason) signatureResult {
		return signatureResult{reason: reason, version: version}
	}

	if version == 1 && a.cfg.RequireSignatureV2 {
		return fail(rejectV1Refused)
	}
	if version == 2 && !known {
		return fail(rejectUnknownSigner)
	}

	sig := r.Header.Get(serviceauth.SignatureHeader)
	nonce := r.Header.Get(serviceauth.NonceHeader)
	tsInt, err := strconv.ParseInt(r.Header.Get(serviceauth.TimestampHeader), 10, 64)
	if err != nil {
		return fail(rejectMalformedInput)
	}
	if err := a.cfg.ReplayWindow.Validate(time.Unix(tsInt, 0), time.Now()); err != nil {
		return fail(rejectStaleTimestamp)
	}

	// Verify the signature BEFORE claiming the nonce. Otherwise a
	// flood of forged signatures would fill the nonce cache and act
	// as a DoS vector (each forged request burns a (user, nonce) slot
	// for the full TTL).
	if version == 2 {
		// Reads the body up to the digest limit and puts it back for the handler.
		in, err := serviceauth.RequestPayloadV2(r, signer, userID, tenantID, nonce, tsInt)
		if err != nil {
			return fail(rejectUnreadableBody)
		}
		err = serviceauth.VerifyV2(keys, sig, in)
		if reason, bad := classifyVerifyError(err); bad {
			return fail(reason)
		}
	} else {
		in := serviceauth.PayloadInput{
			UserID: userID, TenantID: tenantID, Timestamp: tsInt,
			Nonce: nonce, Method: r.Method, Path: r.URL.Path,
		}
		err = serviceauth.Verify(keys, sig, in)
		if reason, bad := classifyVerifyError(err); bad {
			return fail(reason)
		}
	}

	// Claim the nonce only after the signature is proven valid.
	// Per-user scope means a flood of forged-sig requests cannot
	// exhaust another user's nonce namespace.
	if err := a.cfg.NonceStore.Claim(r.Context(), userID, nonce); errors.Is(err, serviceauth.ErrNonceReused) {
		return fail(rejectReplayNonce)
	} else if err != nil {
		return signatureResult{reason: rejectNonceStoreUnavailable, version: version, err: err}
	}
	return signatureResult{ok: true, version: version, signer: signer}
}

// classifyVerifyError maps a serviceauth verification error to a rejection reason.
func classifyVerifyError(err error) (signatureRejectReason, bool) {
	switch {
	case err == nil:
		return "", false
	case errors.Is(err, serviceauth.ErrNoTrustedKeys):
		return rejectNoTrustedKeys, true
	case errors.Is(err, serviceauth.ErrInvalidPayloadInput):
		return rejectMalformedInput, true
	default:
		return rejectInvalidSig, true
	}
}

// hasServiceAuthSignatureHeaders returns true iff all three signature
// headers are present. Used to distinguish "client signed but the sig
// is invalid" (a strong attack signal) from "client did not sign at
// all" (Phase 1 default).
func hasServiceAuthSignatureHeaders(r *http.Request) bool {
	return r.Header.Get(serviceauth.SignatureHeader) != "" &&
		r.Header.Get(serviceauth.TimestampHeader) != "" &&
		r.Header.Get(serviceauth.NonceHeader) != ""
}
