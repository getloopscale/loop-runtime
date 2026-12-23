// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package copyleftprograms

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

const cleanMatrix = `ALL='[{"image":"loopruntime-api","dockerfile":"api/Dockerfile","context":"."},{"image":"loopruntime-clone-runner","dockerfile":"infra/images/clone-runner/Dockerfile","context":"."}]'
`

const cleanDockerfile = "FROM mirror.gcr.io/library/alpine:3.23\nRUN apk add --no-cache ca-certificates\n"

// repo writes files (relative path -> content) under a temporary root that has
// the release workflow and one clean Dockerfile unless the files replace them.
func repo(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	all := map[string]string{
		releaseWorkflow:                        cleanMatrix,
		"infra/images/clone-runner/Dockerfile": cleanDockerfile,
	}
	for k, v := range files {
		all[k] = v
	}
	for rel, content := range all {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func mustCheck(t *testing.T, root string) *Outcome {
	t.Helper()
	out, err := Check(Config{Root: root})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	return out
}

func requireViolation(t *testing.T, out *Outcome, want ...string) {
	t.Helper()
	if out.Pass || out.Verdict() != verdict.Fail {
		t.Fatalf("want a failing outcome, got %+v", out)
	}
	for _, v := range out.Violations {
		ok := true
		for _, w := range want {
			ok = ok && strings.Contains(v, w)
		}
		if ok {
			return
		}
	}
	t.Fatalf("no violation names all of %q: %q", want, out.Violations)
}

func TestACleanTreePasses(t *testing.T) {
	out := mustCheck(t, repo(t, map[string]string{
		"api/Dockerfile": "FROM mirror.gcr.io/library/golang:1.26 AS build\n# mc used to live here; the comment is not a program.\nRUN go build ./...\n",
	}))
	if !out.Pass || len(out.Violations) != 0 || out.Dockerfiles != 2 || out.Images != 2 {
		t.Fatalf("clean tree must pass with both Dockerfiles and both images read: %+v", out)
	}
}

func TestTheMinIOClientBuiltFromSourceFails(t *testing.T) {
	out := mustCheck(t, repo(t, map[string]string{
		"infra/images/clone-runner/Dockerfile": cleanDockerfile +
			"RUN git clone --depth 1 https://github.com/minio/mc.git /src/mc\n" +
			"COPY --from=mc-build /out/mc /usr/bin/mc\n",
	}))
	requireViolation(t, out, "infra/images/clone-runner/Dockerfile:3", "MinIO client (mc)", "AGPL-3.0")
	requireViolation(t, out, "infra/images/clone-runner/Dockerfile:4", "/usr/bin/mc")
}

func TestTheMinIOServerFailsWhereverADockerfileFetchesIt(t *testing.T) {
	for name, line := range map[string]string{
		"source":        "RUN git clone https://github.com/minio/minio /src/minio",
		"image":         "COPY --from=quay.io/minio/minio:RELEASE.2025 /usr/bin/minio /minio",
		"base image":    "FROM minio/minio@sha256:0000",
		"command line":  `CMD ["sh", "-c", "minio server /data"]`,
		"download":      "ADD https://dl.min.io/server/minio/release/linux-amd64/minio /usr/bin/minio",
		"local binary":  "COPY minio /usr/local/bin/minio",
		"into the PATH": "COPY --chmod=0755 minio /usr/bin/",
	} {
		t.Run(name, func(t *testing.T) {
			out := mustCheck(t, repo(t, map[string]string{"infra/images/store/Dockerfile": cleanDockerfile + line + "\n"}))
			requireViolation(t, out, "infra/images/store/Dockerfile", "MinIO server")
		})
	}
}

func TestTheMinIOClientFailsWhereverADockerfileInstallsIt(t *testing.T) {
	for name, line := range map[string]string{
		"download":      "ADD https://dl.min.io/client/mc/release/linux-amd64/mc /usr/local/bin/mc",
		"local binary":  "COPY mc /bin/mc",
		"into the PATH": "COPY mc /usr/local/bin/",
	} {
		t.Run(name, func(t *testing.T) {
			out := mustCheck(t, repo(t, map[string]string{"infra/images/runner/Dockerfile": cleanDockerfile + line + "\n"}))
			requireViolation(t, out, "infra/images/runner/Dockerfile", "MinIO client (mc)")
		})
	}
}

// A program whose name only starts with mc is not the MinIO client.
func TestAProgramNamedLikeTheClientPasses(t *testing.T) {
	out := mustCheck(t, repo(t, map[string]string{
		"infra/images/runner/Dockerfile": cleanDockerfile + "COPY mc-helper /usr/bin/mc-helper\n",
	}))
	if !out.Pass {
		t.Fatalf("mc-helper is not the MinIO client: %q", out.Violations)
	}
}

// minio-go is Apache-2.0 and only a client library: the API and the build
// runner sign S3 requests with it.
func TestThePermissiveMinIOClientLibraryPasses(t *testing.T) {
	out := mustCheck(t, repo(t, map[string]string{
		"api/Dockerfile": cleanDockerfile + "RUN go get github.com/minio/minio-go/v7@v7.0.95\n",
	}))
	if !out.Pass {
		t.Fatalf("minio-go must pass: %q", out.Violations)
	}
}

func TestDockerfilesInTestFixturesAreNotPublished(t *testing.T) {
	out := mustCheck(t, repo(t, map[string]string{
		"infra/tests/testdata/Dockerfile": "FROM minio/minio:latest\n",
	}))
	if !out.Pass {
		t.Fatalf("a fixture Dockerfile is not an image we publish: %q", out.Violations)
	}
}

func TestAPublishedMinIOImageFails(t *testing.T) {
	out := mustCheck(t, repo(t, map[string]string{
		releaseWorkflow: strings.Replace(cleanMatrix, `{"image":"loopruntime-api"`,
			`{"image":"loopruntime-minio","dockerfile":"infra/images/minio/Dockerfile","context":"infra/images/minio"},{"image":"loopruntime-api"`, 1),
	}))
	requireViolation(t, out, "release publishes loopruntime-minio", "MinIO server")
}

func TestAnEnvironmentPinOfAMinIOImageFails(t *testing.T) {
	out := mustCheck(t, repo(t, map[string]string{
		"infra/helmfile/environments/staging.yaml": "platformImages:\n  tags:\n    loopruntime-api: \"develop-abc\"\n    loopruntime-minio: \"develop-abc\"\n",
	}))
	requireViolation(t, out, "infra/helmfile/environments/staging.yaml:4", "pins loopruntime-minio")
}

func TestAHelmfileInstallingTheMinIOChartFails(t *testing.T) {
	out := mustCheck(t, repo(t, map[string]string{
		"infra/helmfile/core.helmfile.yaml.gotmpl": "releases:\n  - name: minio\n    chart: minio/minio\n  - name: mcp\n    chart: ../../charts/loop-runtime-mcp\n",
	}))
	requireViolation(t, out, "core.helmfile.yaml.gotmpl:3", "chart minio/minio")
	if len(out.Violations) != 1 {
		t.Fatalf("only the MinIO chart is a violation: %q", out.Violations)
	}
}

func TestAnImageWhoseNameOnlyContainsTheLettersPasses(t *testing.T) {
	out := mustCheck(t, repo(t, map[string]string{
		"infra/helmfile/environments/dev.yaml": "    loopruntime-mcp-gateway: \"v1\"\n    loopruntime-mcp: \"v1\"\n",
	}))
	if !out.Pass {
		t.Fatalf("mcp is not mc: %q", out.Violations)
	}
}

func TestAScanThatReadsNothingIsAnErrorNotAPass(t *testing.T) {
	if _, err := Check(Config{Root: t.TempDir()}); err == nil {
		t.Fatal("an empty tree must be an error")
	}
	root := repo(t, map[string]string{releaseWorkflow: "jobs: {}\n"})
	if _, err := Check(Config{Root: root}); err == nil || !strings.Contains(err.Error(), "no published image") {
		t.Fatalf("a release workflow with no image must be an error, got %v", err)
	}
}

func TestVerdictIsPassOnlyWhenTheCheckPassed(t *testing.T) {
	if got := (Outcome{Pass: true}).Verdict(); got != verdict.Pass {
		t.Fatalf("passing outcome: Verdict() = %v, want PASS", got)
	}
	if got := (Outcome{}).Verdict(); got != verdict.Fail {
		t.Fatalf("failing outcome: Verdict() = %v, want FAIL", got)
	}
}
