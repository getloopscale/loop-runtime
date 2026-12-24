// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestCoreSecretCopiesFlagsOnlyTheCopiesARoundWrote(t *testing.T) {
	listings := []string{
		// before: a copy an older API left, another tenant's, and a platform Secret.
		"secret-tn-a-web-probe-alpha 100\nsecret-tn-ab-web-probe-alpha 101\nloop-runtime-api-tokens 102\n",
		// after: the leftover untouched, a new copy, and one rewritten in place.
		"secret-tn-a-web-probe-alpha 100\nsecret-tn-a-web-probe-beta 200\nsecret-tn-ab-web-probe-alpha 101\nloop-runtime-api-tokens 102\n",
	}
	call := 0
	var args []string
	kubectl := func(_ context.Context, a ...string) (string, error) {
		args = a
		out := listings[call]
		call++
		return out, nil
	}

	before, err := CoreSecretCopies(context.Background(), kubectl, "tn-a")
	if err != nil {
		t.Fatal(err)
	}
	after, err := CoreSecretCopies(context.Background(), kubectl, "tn-a")
	if err != nil {
		t.Fatal(err)
	}
	after["secret-tn-a-web-probe-alpha"] = "300" // rewritten by an Update

	got := SecretCopiesWrittenSince(before, after)

	want := []string{"secret-tn-a-web-probe-alpha", "secret-tn-a-web-probe-beta"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("written = %v, want %v", got, want)
	}
	if len(before) != 1 {
		t.Errorf("before = %v: only tn-a's copies count, not tn-ab's or platform Secrets", before)
	}
	if strings.Contains(strings.Join(args, " "), ".data") || !strings.Contains(strings.Join(args, " "), ".metadata.resourceVersion") {
		t.Errorf("kubectl args %v must print metadata only", args)
	}
}

func TestSecretCopiesWrittenSinceIgnoresLeftovers(t *testing.T) {
	leftover := map[string]string{"secret-tn-a-web-probe-alpha": "100"}
	if got := SecretCopiesWrittenSince(leftover, leftover); len(got) != 0 {
		t.Errorf("an untouched leftover counted as written: %v", got)
	}
}
