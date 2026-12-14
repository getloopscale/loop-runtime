// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package seed

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// LoopPromptSpanExportSeed gives loopprompt what it needs to send each tenant's
// prompt.resolve spans into that tenant's own looptrace workspace (loop-prompt#67):
// looptrace's OTLP address and a key with the observability:mint-write scope, with which
// loopprompt mints a short-lived write key per workspace.
//
// The key is minted with looptrace's bootstrap token in the default workspace and stored,
// with its id and the address, in the Secret loopprompt reads both from. A stored key is
// kept while looptrace still lists its id as active; otherwise the old id is revoked and a
// new key is minted. loopprompt reads its environment only at boot, so it is rolled when
// the Secret changes. Both values live in one Secret on purpose: loopprompt refuses to boot
// with the address and no key, so it gets both or neither.
type LoopPromptSpanExportSeed struct{}

func NewLoopPromptSpanExportSeed() *LoopPromptSpanExportSeed { return &LoopPromptSpanExportSeed{} }
func (s *LoopPromptSpanExportSeed) Name() string             { return "loopprompt-span-export" }

const (
	// #nosec G101 -- Secret resource and annotation NAMES, not credential values
	loopPromptSpanExportSecret     = "loopprompt-span-export"
	loopPromptSpanExportAnnotation = "runtime.getloopscale.com/span-export-key"
	loopPromptSpanExportKeyName    = "loopprompt-span-export"
	loopPromptDeployment           = "loopprompt"
	looptraceService               = "looptrace"
	looptracePort                  = 4318
	loopPromptSettle               = 180 * time.Second
)

// looptraceTracesURL is where loopprompt sends spans: looptrace's Service in the data plane.
func looptraceTracesURL() string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/v1/traces", looptraceService, dataPlaneNamespace, looptracePort)
}

func (s *LoopPromptSpanExportSeed) deployed(d Deps) (bool, error) {
	if d.CtrlClient == nil {
		return false, fmt.Errorf("no core client to find the data-plane Deployments")
	}
	for _, name := range []string{looptraceService, loopPromptDeployment} {
		var dep appsv1.Deployment
		err := d.CtrlClient.Get(d.Ctx, ctrlclient.ObjectKey{Namespace: dataPlaneNamespace, Name: name}, &dep)
		if isNotFoundErr(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("get deployment %s/%s: %w", dataPlaneNamespace, name, err)
		}
	}
	return true, nil
}

func (s *LoopPromptSpanExportSeed) Run(d Deps) Result {
	ok, err := s.deployed(d)
	if err != nil {
		return Result{Verdict: FAIL, Reason: err.Error()}
	}
	if !ok {
		return Result{Verdict: SKIP, Reason: "looptrace or loopprompt is not deployed in " + dataPlaneNamespace}
	}
	if d.DryRun {
		return Result{Verdict: PASS, Reason: "dry-run: would ensure loopprompt holds a looptrace mint-write key"}
	}
	stored, err := d.Kube.GetSecret(d.Ctx, dataPlaneNamespace, loopPromptSpanExportSecret)
	if err != nil && !isNotFoundErr(err) {
		return Result{Verdict: FAIL, Reason: fmt.Sprintf("read %s/%s: %v", dataPlaneNamespace, loopPromptSpanExportSecret, err)}
	}
	var data map[string][]byte
	if stored != nil {
		data = stored.Data
	}
	note := "kept the stored mint-write key"
	_, err = withLooptraceTunnel(d, func(base string, bootstrap string) (bool, error) {
		id := string(data["mint-key-id"])
		if id != "" && string(data["mint-key"]) != "" {
			active, err := looptraceKeyActive(d.Ctx, base, bootstrap, id)
			if err != nil || active {
				return active, err
			}
		}
		if id != "" {
			// Revoke a key the Secret still names, so a key that is listed but no longer
			// stored never stays usable. 404 means it is already gone.
			if err := revokeLooptraceKey(d.Ctx, base, bootstrap, id); err != nil {
				return false, err
			}
		}
		newID, key, err := mintLooptraceMintWriteKey(d.Ctx, base, bootstrap)
		if err != nil {
			return false, err
		}
		data = map[string][]byte{"mint-key": []byte(key), "mint-key-id": []byte(newID)}
		note = "minted a new mint-write key"
		return true, nil
	})
	if err != nil {
		return Result{Verdict: FAIL, Reason: err.Error()}
	}
	if string(data["otlp-endpoint"]) != looptraceTracesURL() || stored == nil || note != "kept the stored mint-write key" {
		data["otlp-endpoint"] = []byte(looptraceTracesURL())
		if _, err := d.Kube.CreateOrUpdateSecret(d.Ctx, loopPromptSpanExportSecretObject(data)); err != nil {
			return Result{Verdict: FAIL, Reason: fmt.Sprintf("write %s/%s: %v", dataPlaneNamespace, loopPromptSpanExportSecret, err)}
		}
	}
	rolled, err := rollLoopPromptOntoSpanExport(d)
	if err != nil {
		return Result{Verdict: FAIL, Reason: err.Error()}
	}
	return Result{Verdict: PASS, Reason: note + "; " + rolled}
}

// Verify re-checks what Run guarantees: the Secret holds a key looptrace lists as active and
// the address, and loopprompt was started with the Secret as it is now.
func (s *LoopPromptSpanExportSeed) Verify(d Deps) Result {
	ok, err := s.deployed(d)
	if err != nil {
		return Result{Verdict: FAIL, Reason: err.Error()}
	}
	if !ok {
		return Result{Verdict: SKIP, Reason: "looptrace or loopprompt is not deployed in " + dataPlaneNamespace}
	}
	sec, err := d.Kube.GetSecret(d.Ctx, dataPlaneNamespace, loopPromptSpanExportSecret)
	if err != nil {
		return Result{Verdict: FAIL, Reason: fmt.Sprintf("read %s/%s: %v", dataPlaneNamespace, loopPromptSpanExportSecret, err)}
	}
	id := string(sec.Data["mint-key-id"])
	if id == "" || string(sec.Data["mint-key"]) == "" || string(sec.Data["otlp-endpoint"]) != looptraceTracesURL() {
		return Result{Verdict: FAIL, Reason: fmt.Sprintf("%s/%s is incomplete — run the seed again", dataPlaneNamespace, loopPromptSpanExportSecret)}
	}
	active, err := withLooptraceTunnel(d, func(base string, bootstrap string) (bool, error) {
		return looptraceKeyActive(d.Ctx, base, bootstrap, id)
	})
	if err != nil {
		return Result{Verdict: FAIL, Reason: err.Error()}
	}
	if !active {
		return Result{Verdict: FAIL, Reason: "looptrace no longer lists the stored mint-write key — run the seed again"}
	}
	var dep appsv1.Deployment
	if err := d.CtrlClient.Get(d.Ctx, ctrlclient.ObjectKey{Namespace: dataPlaneNamespace, Name: loopPromptDeployment}, &dep); err != nil {
		return Result{Verdict: FAIL, Reason: fmt.Sprintf("get %s/%s: %v", dataPlaneNamespace, loopPromptDeployment, err)}
	}
	if dep.Spec.Template.Annotations[loopPromptSpanExportAnnotation] != spanExportDigest(sec) {
		return Result{Verdict: FAIL, Reason: "loopprompt was not started with the span export Secret as it is now — run the seed again"}
	}
	return Result{Verdict: PASS, Reason: "loopprompt holds an active looptrace mint-write key"}
}

func loopPromptSpanExportSecretObject(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: dataPlaneNamespace,
			Name:      loopPromptSpanExportSecret,
			Labels: map[string]string{
				"app.kubernetes.io/name":       loopPromptSpanExportSecret,
				"app.kubernetes.io/managed-by": "loop-runtime-ops-seed-loopprompt-span-export",
			},
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
}

// spanExportDigest names the Secret by its resource version, never its contents, so nothing
// derived from the key lands on the pod template.
func spanExportDigest(sec *corev1.Secret) string {
	sum := sha256.Sum256([]byte(loopPromptSpanExportSecret + "@" + sec.ResourceVersion))
	return hex.EncodeToString(sum[:8])
}

// rollLoopPromptOntoSpanExport rolls loopprompt when its pods were not started with the
// Secret as stored now, and waits for it.
func rollLoopPromptOntoSpanExport(d Deps) (string, error) {
	sec, err := d.Kube.GetSecret(d.Ctx, dataPlaneNamespace, loopPromptSpanExportSecret)
	if err != nil {
		return "", fmt.Errorf("read %s/%s: %w", dataPlaneNamespace, loopPromptSpanExportSecret, err)
	}
	want := spanExportDigest(sec)
	var dep appsv1.Deployment
	key := ctrlclient.ObjectKey{Namespace: dataPlaneNamespace, Name: loopPromptDeployment}
	if err := d.CtrlClient.Get(d.Ctx, key, &dep); err != nil {
		return "", fmt.Errorf("get %s/%s: %w", dataPlaneNamespace, loopPromptDeployment, err)
	}
	if dep.Spec.Template.Annotations[loopPromptSpanExportAnnotation] == want {
		return "loopprompt already runs on this key", nil
	}
	base := dep.DeepCopy()
	if dep.Spec.Template.Annotations == nil {
		dep.Spec.Template.Annotations = map[string]string{}
	}
	dep.Spec.Template.Annotations[loopPromptSpanExportAnnotation] = want
	if err := d.CtrlClient.Patch(d.Ctx, &dep, ctrlclient.MergeFrom(base)); err != nil {
		return "", fmt.Errorf("roll %s/%s onto the span export key: %w", dataPlaneNamespace, loopPromptDeployment, err)
	}
	if err := waitForRolloutSettled(d.Ctx, d.CtrlClient, dataPlaneNamespace, loopPromptDeployment, d.settleTimeout(loopPromptSettle)); err != nil {
		return "", fmt.Errorf("loopprompt did not settle on the span export key: %w", err)
	}
	return "loopprompt rolled onto the key", nil
}

// withLooptraceTunnel opens a tunnel to looptrace and runs fn with its address and bootstrap token.
func withLooptraceTunnel(d Deps, fn func(base, bootstrap string) (bool, error)) (bool, error) {
	spec := dataPlaneAdminKey{service: looptraceService, port: looptracePort, adminReadPath: "/v1/admin/keys"}
	bootstrap, err := dataPlaneBootstrapToken(d, spec)
	if err != nil {
		return false, err
	}
	return withDataPlaneTunnel(d, spec, func(base string) (bool, error) { return fn(base, bootstrap) })
}

// looptraceKeyActive reports whether looptrace lists the key id as active in the default workspace.
func looptraceKeyActive(ctx context.Context, base, bootstrap, id string) (bool, error) {
	raw, status, err := looptraceAdminCall(ctx, http.MethodGet, base+"/v1/admin/keys", bootstrap, nil)
	if err != nil {
		return false, err
	}
	if status != http.StatusOK {
		return false, fmt.Errorf("looptrace key list answered HTTP %d: %s", status, snippet(raw))
	}
	var body struct {
		Keys []struct {
			ID string `json:"id"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return false, fmt.Errorf("looptrace key list answered a body that is not JSON")
	}
	for _, k := range body.Keys {
		if k.ID == id {
			return true, nil
		}
	}
	return false, nil
}

func revokeLooptraceKey(ctx context.Context, base, bootstrap, id string) error {
	raw, status, err := looptraceAdminCall(ctx, http.MethodDelete, base+"/v1/admin/keys/"+id, bootstrap, nil)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent && status != http.StatusOK && status != http.StatusNotFound {
		return fmt.Errorf("looptrace revoke of %s answered HTTP %d: %s", id, status, snippet(raw))
	}
	return nil
}

func mintLooptraceMintWriteKey(ctx context.Context, base, bootstrap string) (string, string, error) {
	payload, err := json.Marshal(map[string]any{
		"name":   loopPromptSpanExportKeyName,
		"scopes": []string{"observability:mint-write"},
	})
	if err != nil {
		return "", "", fmt.Errorf("encode looptrace mint: %w", err)
	}
	raw, status, err := looptraceAdminCall(ctx, http.MethodPost, base+"/v1/admin/keys", bootstrap, payload)
	if err != nil {
		return "", "", err
	}
	if status < 200 || status > 299 {
		return "", "", fmt.Errorf("looptrace mint of the mint-write key answered HTTP %d: %s", status, snippet(raw))
	}
	var body struct {
		ID     string `json:"id"`
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || body.ID == "" || body.Secret == "" {
		return "", "", fmt.Errorf("looptrace mint answered HTTP %d without an id and a secret", status)
	}
	return body.ID, body.Secret, nil
}

func looptraceAdminCall(ctx context.Context, method, target, bootstrap string, payload []byte) ([]byte, int, error) {
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, 0, fmt.Errorf("build looptrace %s: %w", method, err)
	}
	req.Header.Set("Authorization", "Bearer "+bootstrap)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := dataPlaneHTTP.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("looptrace %s %s: %w", method, req.URL.Path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, fmt.Errorf("read looptrace %s response: %w", method, err)
	}
	return raw, resp.StatusCode, nil
}
