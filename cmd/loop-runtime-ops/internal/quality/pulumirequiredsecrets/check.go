// Package pulumirequiredsecrets enforces T1.5 of plan
// 2026-05-21-deep-review-remediation: the prod and drill Pulumi stack
// configs must carry the required secret keys as config entries.
//
// Background: prior to this gate, Pulumi.prod.yaml shipped with ZERO
// `secure:` keys. `pulumi preview --stack prod` locally without the
// secrets emitted cryptic provider errors deep in resource creation
// instead of a fail-fast "missing required config" error.
//
// Only config entries count. A key named in a YAML comment configures
// nothing, so it does not satisfy the gate. The staging stack is not
// checked: its secrets are set by the workflow at deploy time.
//
// Migrated from infra/tests/docs/pulumi-required-secrets_test.sh
// (M-Migrate2 continuation 2026-07-07). Hermetic — pure text walk.
package pulumirequiredsecrets

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

const (
	prodStackPath  = "infra/pulumi/Pulumi.prod.yaml"
	drillStackPath = "infra/pulumi-drill/Pulumi.drill.yaml"
)

// requiredProd is the set of secret keys that Pulumi.prod.yaml MUST carry
// as config entries.
var requiredProd = []string{
	"spacesAccessKeyId",
	"spacesSecretAccessKey",
	"digitaloceanToken",
	"cfApiToken",
}

// requiredDrill for the drill stack — drill uses DIGITALOCEAN_TOKEN via env
// var (D7' sponsor override 2026-05-16), so only 3 CF + Spaces keys are
// stored in stack config.
var requiredDrill = []string{
	"cfAccountId",
	"spacesAccessId",
	"spacesSecretKey",
}

// Config controls the check.
type Config struct {
	RepoRoot string
}

// Outcome is the audit summary.
type Outcome struct {
	Failures []string
	// Violation is what the check found wrong (wrapping one of its Err*
	// reasons), or nil. A violation is the check's verdict, never its error.
	Violation error
}

// Verdict is Fail when the check found a violation and Pass otherwise.
func (o Outcome) Verdict() verdict.Verdict {
	if o.Violation != nil {
		return verdict.Fail
	}
	return verdict.Pass
}

// ErrViolations means at least one required secret key is not a config
// entry of its stack file.
var ErrViolations = errors.New("required Pulumi secret key missing from stack file")

// Check runs the audit.
func Check(cfg Config) (Outcome, error) {
	root := cfg.RepoRoot
	if root == "" {
		var err error
		if root, err = os.Getwd(); err != nil {
			return Outcome{}, fmt.Errorf("resolve repo root: %w", err)
		}
	}

	var failures []string

	// Prod stack.
	if prodBody, err := os.ReadFile(filepath.Join(root, prodStackPath)); err != nil {
		failures = append(failures, fmt.Sprintf("%s missing", prodStackPath))
	} else {
		for _, key := range requiredProd {
			if !hasKeyMention(string(prodBody), key) {
				failures = append(failures, fmt.Sprintf("prod: required secret '%s' is not a config entry in %s", key, prodStackPath))
			}
		}
	}

	// Drill stack — TOLERATE ABSENCE (bash guard also gates behind `-f`).
	if drillBody, err := os.ReadFile(filepath.Join(root, drillStackPath)); err == nil {
		for _, key := range requiredDrill {
			if !hasKeyMention(string(drillBody), key) {
				failures = append(failures, fmt.Sprintf("drill: required secret '%s' is not a config entry in %s", key, drillStackPath))
			}
		}
	}

	if len(failures) > 0 {
		return Outcome{Failures: failures, Violation: ErrViolations}, nil
	}
	return Outcome{}, nil
}

// hasKeyMention matches the key as a bare config entry or a namespaced
// config entry (`<ns>:<key>:`). Line-anchored via (?m); comments never match.
func hasKeyMention(body, key string) bool {
	esc := regexp.QuoteMeta(key)
	re := regexp.MustCompile(`(?m)^\s*` + esc + `:|^\s*[a-z][a-z0-9-]*:` + esc + `:`)
	return re.MatchString(body)
}
