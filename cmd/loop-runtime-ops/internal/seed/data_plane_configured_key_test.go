// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package seed

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// loopskills does not mint loop-console's key: it is started with a static platform credential
// (LOOPSKILLS_PLATFORM_ADMIN_KEY), and loop-console must present the same value. Its only route
// that takes the credential mints a tenant key, so checking it by calling would mint one per
// deploy. The seed copies the value the service runs with, from the service's own Secret.
const (
	skillsSecretField = "platform-admin-key"
	skillsConsoleURL  = "http://loopskills.loop-runtime-data-plane.svc.cluster.local:8080"
)

func configuredKeyDeps(t *testing.T, objs ...ctrlclient.Object) (Deps, ctrlclient.Client) {
	t.Helper()
	base := []ctrlclient.Object{
		readyDeployment("loop-runtime-system", "loop-console"),
		readyDeployment(dataPlaneNamespace, "loopskills"),
	}
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(append(base, objs...)...).Build()
	return Deps{
		Ctx:                  context.Background(),
		Kube:                 NewKubeClient(c),
		CtrlClient:           c,
		RolloutSettleTimeout: 50 * time.Millisecond,
		PortForwardCtor: func(context.Context, TunnelTarget) (*Tunnel, error) {
			return nil, errors.New("a configured key needs no tunnel")
		},
	}, c
}

func skillsServiceSecret(value string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: dataPlaneNamespace, Name: "loopskills"},
		Data:       map[string][]byte{skillsSecretField: []byte(value)},
	}
}

func skillsConsoleData(t *testing.T, c ctrlclient.Client) map[string][]byte {
	t.Helper()
	var s corev1.Secret
	if err := c.Get(context.Background(), fakeKey("loop-runtime-system", "loopskills-platform-admin"), &s); err != nil {
		return nil
	}
	return s.Data
}

func TestDataPlaneAdminKeysGivesLoopskillsTheKeyItRunsWith(t *testing.T) {
	d, c := configuredKeyDeps(t, skillsServiceSecret("skills-configured"))

	got := NewDataPlaneAdminKeysSeed().Run(d)

	if got.Verdict != PASS {
		t.Fatalf("Verdict = %s (%s), want PASS", got.Verdict, got.Reason)
	}
	data := skillsConsoleData(t, c)
	if k := string(data["SKILLS_PLATFORM_ADMIN_KEY"]); k != "skills-configured" {
		t.Errorf("SKILLS_PLATFORM_ADMIN_KEY = %q, want the value loopskills runs with", k)
	}
	if u := string(data["SKILLS_BASE_URL"]); u != skillsConsoleURL {
		t.Errorf("SKILLS_BASE_URL = %q, want %q", u, skillsConsoleURL)
	}
}

func TestDataPlaneAdminKeysWritesNothingForLoopskillsWithoutAConfiguredKey(t *testing.T) {
	// An address with no key stops loop-console in production mode, so nothing is written.
	d, c := configuredKeyDeps(t, skillsServiceSecret(""))

	got := NewDataPlaneAdminKeysSeed().Run(d)

	if got.Verdict != FAIL {
		t.Fatalf("Verdict = %s (%s), want FAIL", got.Verdict, got.Reason)
	}
	if data := skillsConsoleData(t, c); data != nil {
		t.Errorf("a Secret was written without a key: keys %v", keysOf(data))
	}
}

func TestDataPlaneAdminKeysVerifyFailsWhenLoopskillsRunsWithAnotherKey(t *testing.T) {
	// The platform secret was rotated: loopskills restarts with the new value while the console
	// still holds the old one, and every tenant mint the console attempts is refused.
	d, c := configuredKeyDeps(t, skillsServiceSecret("skills-before"))
	if got := NewDataPlaneAdminKeysSeed().Run(d); got.Verdict != PASS {
		t.Fatalf("Run: %s (%s)", got.Verdict, got.Reason)
	}
	var svc corev1.Secret
	if err := c.Get(context.Background(), fakeKey(dataPlaneNamespace, "loopskills"), &svc); err != nil {
		t.Fatal(err)
	}
	svc.Data[skillsSecretField] = []byte("skills-after")
	if err := c.Update(context.Background(), &svc); err != nil {
		t.Fatal(err)
	}

	got := NewDataPlaneAdminKeysSeed().Verify(d)

	if got.Verdict != FAIL {
		t.Fatalf("Verdict = %s (%s), want FAIL", got.Verdict, got.Reason)
	}
}

func TestDataPlaneAdminKeysVerifyPassesForLoopskillsAfterRun(t *testing.T) {
	d, _ := configuredKeyDeps(t, skillsServiceSecret("skills-configured"))
	if got := NewDataPlaneAdminKeysSeed().Run(d); got.Verdict != PASS {
		t.Fatalf("Run: %s (%s)", got.Verdict, got.Reason)
	}

	got := NewDataPlaneAdminKeysSeed().Verify(d)

	if got.Verdict != PASS {
		t.Fatalf("Verdict = %s (%s), want PASS", got.Verdict, got.Reason)
	}
}

// loopdatabases runs the way loopskills does: a static LOOPDATABASES_PLATFORM_ADMIN_KEY, which
// loop-console presents to POST /v1/platform/keys. Without its Secret the console's Databases
// route stays unmounted and the page says the capability is not enabled.
func TestDataPlaneAdminKeysGivesLoopdatabasesTheKeyItRunsWith(t *testing.T) {
	d, c := configuredKeyDeps(t,
		readyDeployment(dataPlaneNamespace, "loopdatabases"),
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: dataPlaneNamespace, Name: "loopdatabases"},
			Data:       map[string][]byte{"platform-admin-key": []byte("databases-configured")},
		},
		skillsServiceSecret("skills-configured"))

	got := NewDataPlaneAdminKeysSeed().Run(d)

	if got.Verdict != PASS {
		t.Fatalf("Verdict = %s (%s), want PASS", got.Verdict, got.Reason)
	}
	var s corev1.Secret
	if err := c.Get(context.Background(), fakeKey("loop-runtime-system", "loopdatabases-platform-admin"), &s); err != nil {
		t.Fatalf("no loopdatabases-platform-admin Secret for loop-console: %v", err)
	}
	if k := string(s.Data["DATABASES_PLATFORM_ADMIN_KEY"]); k != "databases-configured" {
		t.Errorf("DATABASES_PLATFORM_ADMIN_KEY = %q, want the value loopdatabases runs with", k)
	}
	want := "http://loopdatabases.loop-runtime-data-plane.svc.cluster.local:8080"
	if u := string(s.Data["DATABASES_BASE_URL"]); u != want {
		t.Errorf("DATABASES_BASE_URL = %q, want %q", u, want)
	}
}
