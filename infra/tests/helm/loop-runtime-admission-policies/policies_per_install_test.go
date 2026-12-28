//go:build helm_render

package loopruntimeadmissionpolicies_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/helm/chartrender"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// A template that holds a ValidatingAdmissionPolicy names, on its first line, the installs
// that render its policies: `{{- /* installs: cell */}}`, `{{- /* installs: cell core */}}`,
// or `{{- /* installs: none */}}` for one no install renders with the chart's own values.
// The line is a template comment, so the render never carries it: the expected set is
// read from the source, apart from the render it is checked against, and a values change
// that drops a policy from an install, or adds one where it does not belong, is caught.
// Every policy of the file shares the declaration, as every one shares the file's gate.
var installsLine = regexp.MustCompile(`^\{\{- /\* installs: ([a-z ]+) \*/\}\}$`)

// declaredPolicies reads the templates of the chart at chartDir and returns, for each
// install, the sorted names of the policies the templates declare for it, and one line for
// every template whose declaration is missing or names an install that does not exist.
func declaredPolicies(t *testing.T, chartDir string) (map[string][]string, []string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(chartDir, "templates", "*.yaml"))
	require.NoError(t, err)
	declared := map[string][]string{}
	var problems []string
	for _, path := range files {
		data, err := os.ReadFile(path) //nolint:gosec // a template of the chart under test
		require.NoError(t, err)
		file := filepath.ToSlash(filepath.Join("templates", filepath.Base(path)))
		names := policyNamesInSource(string(data))
		if len(names) == 0 {
			continue
		}
		first, _, _ := strings.Cut(string(data), "\n")
		m := installsLine.FindStringSubmatch(first)
		if m == nil {
			problems = append(problems, fmt.Sprintf("%s: holds a ValidatingAdmissionPolicy and names no installs on its first line", file))
			continue
		}
		installs := strings.Fields(m[1])
		if slices.Equal(installs, []string{"none"}) {
			continue
		}
		for _, install := range installs {
			if _, ok := installValues[install]; !ok {
				problems = append(problems, fmt.Sprintf("%s: names the install %q, which does not exist", file, install))
				continue
			}
			for _, name := range names {
				if strings.Contains(name, "{{") {
					problems = append(problems, fmt.Sprintf("%s: the policy name %q is not literal", file, name))
					continue
				}
				declared[install] = append(declared[install], name)
			}
		}
	}
	for install := range declared {
		sort.Strings(declared[install])
	}
	return declared, problems
}

// policyNamesInSource returns the metadata name of every ValidatingAdmissionPolicy
// document of a template, as written, with the release name put in.
func policyNamesInSource(source string) []string {
	var names []string
	for _, doc := range strings.Split(source, "\n---\n") {
		lines := strings.Split(doc, "\n")
		if !slices.Contains(lines, "kind: ValidatingAdmissionPolicy") {
			continue
		}
		inMetadata := false
		for _, line := range lines {
			if line == "metadata:" {
				inMetadata = true
				continue
			}
			if name, ok := strings.CutPrefix(line, "  name: "); ok && inMetadata {
				names = append(names, strings.ReplaceAll(name, "{{ .Release.Name }}", releaseName))
				break
			}
		}
	}
	return names
}

// policyDrift returns one line for every template whose declaration is missing or wrong,
// and, rendering the chart at chartDir once for each install, one for every policy that
// install renders and its templates do not declare for it, every policy declared for it
// that it does not render, and every policy rendered without exactly one binding. An
// empty result means each install renders exactly the policies its templates declare.
func policyDrift(t *testing.T, chartDir string) []string {
	t.Helper()
	declared, drift := declaredPolicies(t, chartDir)
	installs := make([]string, 0, len(installValues))
	for install := range installValues {
		installs = append(installs, install)
	}
	sort.Strings(installs)

	for _, install := range installs {
		want := declared[install]
		policies, bindings := renderedPolicies(t, chartDir, installValues[install])
		for _, name := range policies {
			if !slices.Contains(want, name) {
				drift = append(drift, fmt.Sprintf("%s: renders %s, which no template declares for it", install, name))
			}
		}
		for _, name := range want {
			if !slices.Contains(policies, name) {
				drift = append(drift, fmt.Sprintf("%s: does not render %s, which its template declares for it", install, name))
			}
		}
		for _, name := range policies {
			if n := bindings[name]; n != 1 {
				drift = append(drift, fmt.Sprintf("%s: %s has %d bindings, want 1", install, name, n))
			}
		}
	}
	return drift
}

// renderedPolicies renders the chart at chartDir with values.yaml and, when valuesFile is
// not empty, that file of the chart over it. It returns the sorted names of the
// ValidatingAdmissionPolicies and the number of bindings that name each policy.
func renderedPolicies(t *testing.T, chartDir, valuesFile string) ([]string, map[string]int) {
	t.Helper()
	overlay := ""
	if valuesFile != "" {
		overlay = filepath.Join(chartDir, valuesFile)
	}
	opts, err := chartrender.NewOptions(chartDir, overlay)
	require.NoError(t, err)
	rendered, err := chartrender.RenderTemplateE(t, opts, chartDir, releaseName, nil)
	require.NoError(t, err)

	var policies []string
	for _, d := range chartrender.SplitYAMLByKind(rendered, "ValidatingAdmissionPolicy") {
		var v vapDoc
		require.NoError(t, yaml.Unmarshal([]byte(d), &v))
		policies = append(policies, v.Metadata.Name)
	}
	sort.Strings(policies)
	bindings := map[string]int{}
	for _, d := range chartrender.SplitYAMLByKind(rendered, "ValidatingAdmissionPolicyBinding") {
		var b vapBindingDoc
		require.NoError(t, yaml.Unmarshal([]byte(d), &b))
		bindings[b.Spec.PolicyName]++
	}
	return policies, bindings
}

// copyChart copies the chart to a directory of the test, so a test can change one file of
// it and render the result.
func copyChart(t *testing.T) string {
	t.Helper()
	src, err := chartrender.ChartPath(chartName)
	require.NoError(t, err)
	dst := filepath.Join(t.TempDir(), chartName)
	require.NoError(t, os.CopyFS(dst, os.DirFS(src)))
	return dst
}

// editChartFile replaces the one occurrence of old in a file of the chart copy.
func editChartFile(t *testing.T, chartDir, file, old, replacement string) {
	t.Helper()
	path := filepath.Join(chartDir, file)
	data, err := os.ReadFile(path) //nolint:gosec // a file of the test's own chart copy
	require.NoError(t, err)
	require.Equalf(t, 1, strings.Count(string(data), old), "%s must hold %q exactly once", file, old)
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(string(data), old, replacement, 1)), 0o600))
}

const addedPolicy = `---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: loop-runtime-policy-added-by-a-test
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: [""]
        apiVersions: ["v1"]
        operations: ["CREATE"]
        resources: ["configmaps"]
  validations:
    - expression: "true"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: loop-runtime-policy-added-by-a-test
spec:
  policyName: loop-runtime-policy-added-by-a-test
  validationActions: [Deny]
{{- end }}
`

// A policy added to a template the cells install is expected on the cells, with no
// change to this test. Each policy added to the chart used to fail the suite until
// someone added its name here too.
func TestAdmission_APolicyAddedToACellTemplateNeedsNoChangeToTheTest(t *testing.T) {
	t.Parallel()
	chartDir := copyChart(t)
	editChartFile(t, chartDir, "templates/vap-cell-registry.yaml", "{{- end }}\n", addedPolicy)
	require.Empty(t, policyDrift(t, chartDir))
}

// A policy the cells stop rendering is caught, though its template is still there.
func TestAdmission_APolicyMissingFromAnInstallIsCaught(t *testing.T) {
	t.Parallel()
	chartDir := copyChart(t)
	editChartFile(t, chartDir, "values.yaml", "  requireResourceLimits: true\n", "  requireResourceLimits: false\n")
	drift := policyDrift(t, chartDir)
	require.Len(t, drift, 1, "%v", drift)
	require.Contains(t, drift[0], "cell: does not render loop-runtime-require-resource-limits")
}

// A cell policy that core starts rendering is caught.
func TestAdmission_APolicyInTheWrongInstallIsCaught(t *testing.T) {
	t.Parallel()
	chartDir := copyChart(t)
	editChartFile(t, chartDir, "values-mgmt.yaml", "  disallowLatestTag: false\n", "  disallowLatestTag: true\n")
	drift := policyDrift(t, chartDir)
	require.Len(t, drift, 1, "%v", drift)
	require.Contains(t, drift[0], "core: renders loop-runtime-disallow-latest-tag")
}

// A template that holds a policy says which installs it belongs to. Without that, the
// test could not tell a policy left out on purpose from one that went missing.
func TestAdmission_ATemplateWithAPolicyMustNameItsInstalls(t *testing.T) {
	t.Parallel()
	chartDir := copyChart(t)
	path := filepath.Join(chartDir, "templates", "vap-disallow-latest-tag.yaml")
	data, err := os.ReadFile(path) //nolint:gosec // a file of the test's own chart copy
	require.NoError(t, err)
	first, rest, _ := strings.Cut(string(data), "\n")
	require.Contains(t, first, "installs:")
	require.NoError(t, os.WriteFile(path, []byte(rest), 0o600))
	require.Contains(t, policyDrift(t, chartDir),
		"templates/vap-disallow-latest-tag.yaml: holds a ValidatingAdmissionPolicy and names no installs on its first line")
}
