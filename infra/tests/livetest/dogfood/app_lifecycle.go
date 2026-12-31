// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/pkg/domain"
	"github.com/getloopscale/loop-runtime/pkg/sourceupload"
)

// The building blocks of the app lifecycle journey
// (journey_app_lifecycle_live_test.go): a real app deployed through the public
// API, the way the CLI deploys one. Nothing here is tied to Ginkgo, so the
// hermetic tests in app_lifecycle_test.go cover it without staging.

const (
	// ProbeProject is the project the journey creates and deploys to. It is
	// the journey's own: nothing else uses the name, so a rerun reuses what
	// it finds. See EnsureProject for the one case it deploys elsewhere.
	ProbeProject = "staging-validate"
	// ProbeApp is the one service of the probe app (fixtures/env-probe).
	ProbeApp = "app"
	// ProbeEnvironment is where the journey deploys.
	ProbeEnvironment = "production"
	// PromotedEnvironment is where the journey promotes what it deployed. It
	// does not exist until the promote creates it.
	PromotedEnvironment = "promoted"
	// ProbePort is the port the probe app listens on.
	ProbePort = 3000

	// CellContextsEnv names the kubectl contexts of the cells, separated by
	// spaces. The journey reads the app's Rollout from the one that has it.
	CellContextsEnv = "LOOP_RUNTIME_DOGFOOD_CELL_CONTEXTS"

	probeFixtureRoot  = "fixtures/env-probe"
	probeManifestPath = ".loopzero/services.json"
)

// all: so the embed includes .loop-runtime, which holds the manifest.
//
//go:embed all:fixtures/env-probe
var probeFixture embed.FS

// ProbeAppManifest is the services.json of the probe app for a deploy to
// project. The API files a source under the project its manifest names, so
// the fixture's own name is replaced when the journey deploys elsewhere.
func ProbeAppManifest(project string) ([]byte, error) {
	raw, err := probeFixture.ReadFile(probeFixtureRoot + "/" + probeManifestPath)
	if err != nil {
		return nil, fmt.Errorf("read the probe app manifest: %w", err)
	}
	if project == ProbeProject {
		return raw, nil
	}
	// The manifest has one "project" line; replacing the name there keeps
	// every other byte, and with them the key order the fixture is read in.
	fixtureLine := fmt.Sprintf("%q: %q", "project", ProbeProject)
	if bytes.Count(raw, []byte(fixtureLine)) != 1 {
		return nil, fmt.Errorf("the probe app manifest does not name project %s exactly once", ProbeProject)
	}
	return bytes.Replace(raw, []byte(fixtureLine), []byte(fmt.Sprintf("%q: %q", "project", project)), 1), nil
}

// ProbeAppBundle is the source bundle of the probe app for a deploy to
// project: a tar.gz of the fixture. The bytes are the same on every call for
// a project (sorted entries, no timestamps, no owner), because the API derives
// the source id from the content and reuses the image of a source it has
// already built.
func ProbeAppBundle(project string) ([]byte, error) {
	return probeBundle(project, nil)
}

// probeBundle is ProbeAppBundle with extra files added at the root of the bundle, in the
// order of their names after the fixture's own files. A name the fixture already has is
// refused: the bundle would hold it twice.
func probeBundle(project string, extra map[string][]byte) ([]byte, error) {
	var paths []string
	err := fs.WalkDir(probeFixture, probeFixtureRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk the probe app fixture: %w", err)
	}
	sort.Strings(paths)

	var out bytes.Buffer
	gz, err := gzip.NewWriterLevel(&out, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	tw := tar.NewWriter(gz)
	for _, path := range paths {
		data, err := probeFixture.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		if strings.HasSuffix(path, "/"+probeManifestPath) {
			if data, err = ProbeAppManifest(project); err != nil {
				return nil, err
			}
		}
		header := &tar.Header{
			Name: strings.TrimPrefix(path, probeFixtureRoot+"/"), Mode: 0o644, Size: int64(len(data)),
			Typeflag: tar.TypeReg, Format: tar.FormatPAX,
		}
		if err := tw.WriteHeader(header); err != nil {
			return nil, fmt.Errorf("bundle %s: %w", path, err)
		}
		if _, err := tw.Write(data); err != nil {
			return nil, fmt.Errorf("bundle %s: %w", path, err)
		}
	}
	names := make([]string, 0, len(extra))
	for name := range extra {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, err := fs.Stat(probeFixture, probeFixtureRoot+"/"+name); err == nil {
			return nil, fmt.Errorf("the probe app fixture already has %s", name)
		}
		data := extra[name]
		header := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if err := tw.WriteHeader(header); err != nil {
			return nil, fmt.Errorf("bundle %s: %w", name, err)
		}
		if _, err := tw.Write(data); err != nil {
			return nil, fmt.Errorf("bundle %s: %w", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// NewSecretValue returns a random value for a secret: 64 hex characters.
func NewSecretValue() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("random secret value: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

// SecretDigest is the SHA-256 of a value, in hex: what the probe app answers
// for a variable. The journey compares digests, never values.
func SecretDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// TenantNamespace is the namespace of a project's environment on its cell.
func TenantNamespace(tenantID, project, environment string) string {
	return "loop-runtime-" + tenantID + "-" + project + "-" + environment
}

// WaitFor calls check every interval until it reports true, and fails
// after timeout with the step and the last state check described. Every wait
// of the journey goes through it, so none is unbounded and each failure says
// which step stopped and what it last saw.
//
// A read still in flight when the deadline passes is cut by it, and the state
// it reports is the cut rather than what it went to read. Then check runs once
// more on ctx, which bounds that read, and the error names what it saw.
func WaitFor(ctx context.Context, step string, timeout, interval time.Duration, check func(context.Context) (bool, string)) error {
	waiting, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	last := "nothing observed"
	for {
		ok, state := check(waiting)
		if ok {
			return nil
		}
		if waiting.Err() != nil {
			if _, read := check(ctx); read != "" {
				state = read
			}
		}
		if state != "" {
			last = state
		}
		select {
		case <-waiting.Done():
			return fmt.Errorf("%s: not within %s; last state: %s", step, timeout, last)
		case <-time.After(interval):
		}
	}
}

// BuildOutcome reduces a build status to running, succeeded or failed.
func BuildOutcome(status string) string {
	switch strings.ToUpper(status) {
	case "SUCCEEDED":
		return "succeeded"
	case "FAILED", "CANCELLED", "CANCELED", "TIMED_OUT", "DEPLOY_FAILED", "BUILD_FAILED":
		return "failed"
	default:
		return "running"
	}
}

// Engine calls the engine API through the cloud service's /engine proxy, with
// the validation identity's token: the path the console and the CLI use.
type Engine struct {
	base   string
	token  string
	client *http.Client
	// deletionPoll is how often DeleteProject reads a running deletion.
	deletionPoll time.Duration
}

// EngineRefusal is a non-2xx answer of the engine: the request and what the API said.
type EngineRefusal struct {
	Method, Path string
	Status       int
	Body         string
}

func (r *EngineRefusal) Error() string {
	return fmt.Sprintf("%s %s answered HTTP %d: %s", r.Method, r.Path, r.Status, r.Body)
}

// NewEngine returns a client for env's engine, authenticated with token.
func NewEngine(env Env, token string) *Engine {
	return &Engine{base: strings.TrimRight(env.CloudBaseURL, "/") + "/engine", token: token, client: env.HTTPClient,
		deletionPoll: 2 * time.Second}
}

// answerLimit bounds what the engine reads of an API answer: every answer of the API the
// journeys read is a JSON object of a few KiB, apart from an SBOM (sbomDownloadLimit).
const answerLimit = 4 << 20

// readBounded reads r whole, and fails naming limit when it holds more: a body cut at the
// limit would otherwise fail as a JSON error far from its cause.
func readBounded(r io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("body exceeds %d bytes", limit)
	}
	return raw, nil
}

// do sends one request and decodes a 2xx JSON answer into out (nil to ignore
// it). A refusal names the request and the API's answer. It never includes
// what was sent, which may be a secret value.
func (e *Engine) do(ctx context.Context, method, path string, headers map[string]string, body io.Reader, out any) error {
	_, err := e.doBounded(ctx, method, path, headers, body, out, answerLimit)
	return err
}

// doBounded is do with limit bounding the answer, and returns how many bytes it held.
func (e *Engine) doBounded(ctx context.Context, method, path string, headers map[string]string, body io.Reader, out any, limit int64) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, e.base+path, body)
	if err != nil {
		return 0, fmt.Errorf("build %s %s: %w", method, path, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.token)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := readBounded(resp.Body, limit)
	if err != nil {
		return 0, fmt.Errorf("%s %s: read the answer: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return len(raw), &EngineRefusal{Method: method, Path: path, Status: resp.StatusCode, Body: truncate(string(raw), 400)}
	}
	if out == nil || len(raw) == 0 {
		return len(raw), nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return len(raw), fmt.Errorf("%s %s: the answer is not JSON: %w", method, path, err)
	}
	return len(raw), nil
}

func (e *Engine) json(ctx context.Context, method, path string, headers map[string]string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode the body of %s %s: %w", method, path, err)
		}
		if err := refuseAReservedEnvironment(method, path, raw); err != nil {
			return err
		}
		body = bytes.NewReader(raw)
		if headers == nil {
			headers = map[string]string{}
		}
		headers["Content-Type"] = "application/json"
	}
	return e.do(ctx, method, path, headers, body, out)
}

// refuseAReservedEnvironment fails a request to create an environment the API refuses to
// create (domain.ReservedEnvironmentName), before it is sent: a journey that asks for one is
// wrong, and the unit tests see it without staging. production is the environment a
// project's bootstrap creates; a journey reads it, it never asks for it.
func refuseAReservedEnvironment(method, path string, body []byte) error {
	if method != http.MethodPost || path != "/api/v1/environments" {
		return nil
	}
	var request struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return fmt.Errorf("read the environment name of %s %s: %w", method, path, err)
	}
	if domain.ReservedEnvironmentName(request.Name) {
		return fmt.Errorf("%s %s with name %q: the API refuses a reserved environment name; a project's %s comes from its bootstrap",
			method, path, request.Name, domain.DefaultPermanentEnv)
	}
	return nil
}

// ProbeTarget is the project the journey deploys to.
type ProbeTarget struct {
	Name     string
	TenantID string
	// Reused is true when Name is not the journey's own project: the plan
	// allowed no other, and this one held the slot.
	Reused bool
}

// EnsureProject returns the project to deploy to: name, created unless an
// earlier run left it.
//
// The validation tenant may be on a plan that allows one project. When
// creating name is refused for that reason and exactly one project exists, the
// journey deploys to that one: the tenant exists to be validated on, and a
// project left there would otherwise fail every validation until someone
// deleted it. With several projects in the way it fails, naming them.
func (e *Engine) EnsureProject(ctx context.Context, name string) (ProbeTarget, error) {
	var list struct {
		Projects []struct {
			Name string `json:"name"`
			Team string `json:"team"`
		} `json:"projects"`
	}
	if err := e.json(ctx, http.MethodGet, "/api/v1/projects", nil, nil, &list); err != nil {
		return ProbeTarget{}, err
	}
	var others []string
	for _, project := range list.Projects {
		if project.Name == name {
			return ProbeTarget{Name: name, TenantID: project.Team}, nil
		}
		others = append(others, project.Name)
	}
	var created struct {
		Team string `json:"team"`
	}
	err := e.json(ctx, http.MethodPost, "/api/v1/projects", idempotencyKey(), map[string]string{"name": name}, &created)
	switch {
	case err == nil && created.Team != "":
		return ProbeTarget{Name: name, TenantID: created.Team}, nil
	case err == nil:
		return ProbeTarget{}, fmt.Errorf("POST /api/v1/projects answered no team for %s", name)
	case isPlanRefusal(err) && len(list.Projects) == 1:
		return ProbeTarget{Name: list.Projects[0].Name, TenantID: list.Projects[0].Team, Reused: true}, nil
	default:
		return ProbeTarget{}, fmt.Errorf("%w (the tenant's other projects: %v)", err, others)
	}
}

// isPlanRefusal reports whether the API refused a project for the plan's
// project count.
func isPlanRefusal(err error) bool {
	return strings.Contains(err.Error(), "HTTP 402") && strings.Contains(err.Error(), "projects-exceed-plan")
}

// UploadSource uploads a source bundle with its manifest and returns the
// source id. The manifest part goes first: the API refuses another order.
func (e *Engine) UploadSource(ctx context.Context, manifest, bundle []byte) (string, error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := writePart(form, "services_json", "services.json", "application/json", manifest); err != nil {
		return "", err
	}
	if err := writePart(form, "bundle", "bundle.tar.gz", "application/octet-stream", bundle); err != nil {
		return "", err
	}
	if err := form.Close(); err != nil {
		return "", err
	}
	var answer json.RawMessage
	headers := map[string]string{"Content-Type": form.FormDataContentType()}
	if err := e.do(ctx, http.MethodPost, "/api/v1/source/upload", headers, &body, &answer); err != nil {
		return "", err
	}
	// A journey builds only a source the answer pins: ch- and the digest of the
	// archive the API stored, with its size and apps.
	sourceID, err := sourceupload.CheckAnswer(answer)
	if err != nil {
		return "", fmt.Errorf("POST /api/v1/source/upload: %w", err)
	}
	return sourceID, nil
}

func writePart(form *multipart.Writer, field, filename, contentType string, data []byte) error {
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, field, filename))
	header.Set("Content-Type", contentType)
	part, err := form.CreatePart(header)
	if err != nil {
		return fmt.Errorf("multipart part %s: %w", field, err)
	}
	_, err = part.Write(data)
	return err
}

// SubmitBuild submits a build (POST /api/v1/builds) and returns its id.
func (e *Engine) SubmitBuild(ctx context.Context, request map[string]any) (string, error) {
	var answer struct {
		BuildID string `json:"build_id"`
	}
	if err := e.json(ctx, http.MethodPost, "/api/v1/builds", idempotencyKey(), request, &answer); err != nil {
		return "", err
	}
	if answer.BuildID == "" {
		return "", fmt.Errorf("POST /api/v1/builds answered no build_id")
	}
	return answer.BuildID, nil
}

// Build is the state of a build.
type Build struct {
	Status string `json:"status"`
	Error  string `json:"error"`
	Apps   []struct {
		Name  string `json:"name"`
		Image string `json:"image"`
	} `json:"apps"`
}

// AppImage is the image the build names for app, "" when it names none.
func (b Build) AppImage(app string) string {
	for _, a := range b.Apps {
		if a.Name == app {
			return a.Image
		}
	}
	return ""
}

// GetBuild reads a build.
func (e *Engine) GetBuild(ctx context.Context, id string) (Build, error) {
	var build Build
	err := e.json(ctx, http.MethodGet, "/api/v1/builds/"+url.PathEscape(id), nil, nil, &build)
	return build, err
}

// ProjectStatus is what the journey reads from a project's status.
type ProjectStatus struct {
	URL           string `json:"url"`
	SyncStatus    string `json:"sync_status"`
	ActiveRelease *struct {
		ID      string `json:"id"`
		BuildID string `json:"build_id"`
		Status  string `json:"status"`
	} `json:"active_release"`
}

// Status reads a project's status in an environment. The API reads it from env
// and answers production for any other parameter (#639).
func (e *Engine) Status(ctx context.Context, project, environment string) (ProjectStatus, error) {
	var status ProjectStatus
	path := "/api/v1/projects/" + url.PathEscape(project) + "/status?env=" + url.QueryEscape(environment)
	err := e.json(ctx, http.MethodGet, path, nil, nil, &status)
	return status, err
}

// CreateProject creates a project and returns the team it belongs to. Unlike EnsureProject it
// never deploys elsewhere: a refusal, by the plan or otherwise, is returned as it came.
func (e *Engine) CreateProject(ctx context.Context, name string) (string, error) {
	var created struct {
		Team string `json:"team"`
	}
	if err := e.json(ctx, http.MethodPost, "/api/v1/projects", idempotencyKey(), map[string]string{"name": name}, &created); err != nil {
		return "", err
	}
	if created.Team == "" {
		return "", fmt.Errorf("POST /api/v1/projects answered no team for %s", name)
	}
	return created.Team, nil
}

// projectDeletion is the deletion a DELETE of a project answers with 202 (#1011).
type projectDeletion struct {
	State     string `json:"state"`
	Step      string `json:"step"`
	LastError string `json:"last_error"`
	StatusURL string `json:"status_url"`
}

// DeleteProject deletes a project and, with it, its environments on every cell, and
// returns once the deletion finished: the API answers 202 and deletes in the background,
// retrying until it is done, so ctx bounds the wait. A project that is already gone (404)
// counts as deleted, so a clean-up can run twice. An API that deletes before it answers
// (200) is done at once.
func (e *Engine) DeleteProject(ctx context.Context, name string) error {
	var deletion projectDeletion
	err := e.json(ctx, http.MethodDelete, "/api/v1/projects/"+url.PathEscape(name), idempotencyKey(), nil, &deletion)
	if err != nil || deletion.StatusURL == "" {
		return ignoreGone(err)
	}
	for deletion.State != "deleted" {
		select {
		case <-ctx.Done():
			return fmt.Errorf("the deletion of project %s did not finish (step %q, last error %q): %w",
				name, deletion.Step, deletion.LastError, ctx.Err())
		case <-time.After(e.deletionPoll):
		}
		var current projectDeletion
		if err := e.json(ctx, http.MethodGet, deletion.StatusURL, nil, nil, &current); err != nil {
			if ctx.Err() != nil {
				continue // reported with the last state read
			}
			return fmt.Errorf("follow the deletion of project %s: %w", name, err)
		}
		current.StatusURL = deletion.StatusURL
		deletion = current
	}
	return nil
}

// DeleteTenant asks for the deletion of a team. A team that is already gone (404) counts
// as deleted.
func (e *Engine) DeleteTenant(ctx context.Context, id string) error {
	return ignoreGone(e.json(ctx, http.MethodDelete, "/api/v1/tenants/"+url.PathEscape(id), idempotencyKey(), nil, nil))
}

func ignoreGone(err error) error {
	var refusal *EngineRefusal
	if errors.As(err, &refusal) && refusal.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// SetSecret sets one secret of an app. The value is sent and never echoed.
func (e *Engine) SetSecret(ctx context.Context, project, environment, app, name, value string) error {
	path := "/api/v1/secrets?project=" + url.QueryEscape(project)
	body := map[string]string{"name": name, "value": value, "environment": environment, "app": app}
	return e.json(ctx, http.MethodPost, path, idempotencyKey(), body, nil)
}

// Promote promotes the active release of an environment to another one and
// returns the id of the release it created there.
func (e *Engine) Promote(ctx context.Context, project, from, to string) (string, error) {
	var answer struct {
		NewRelease string `json:"new_release"`
	}
	path := "/api/v1/projects/" + url.PathEscape(project) + "/promote"
	if err := e.json(ctx, http.MethodPost, path, idempotencyKey(), map[string]string{"from": from, "to": to}, &answer); err != nil {
		return "", err
	}
	if answer.NewRelease == "" {
		return "", fmt.Errorf("POST %s answered no new_release", path)
	}
	return answer.NewRelease, nil
}

// Rollback brings the previous release of an environment back and returns its
// id. The answer comes before the cells run it: the release is the active one
// once the rollback completed.
func (e *Engine) Rollback(ctx context.Context, project, environment string) (string, error) {
	var answer struct {
		ReactivatedRelease string `json:"reactivated_release"`
	}
	path := "/api/v1/projects/" + url.PathEscape(project) + "/rollback"
	if err := e.json(ctx, http.MethodPost, path, idempotencyKey(), map[string]string{"environment": environment}, &answer); err != nil {
		return "", err
	}
	if answer.ReactivatedRelease == "" {
		return "", fmt.Errorf("POST %s answered no reactivated_release", path)
	}
	return answer.ReactivatedRelease, nil
}

// Scale sets the replica count of an app.
func (e *Engine) Scale(ctx context.Context, project, environment, app string, replicas int) error {
	_, err := e.ScaleAnswer(ctx, project, environment, app, replicas)
	return err
}

// ScaleAnswer is Scale, and returns the status the API answered: "applied",
// "no_change", "saved", or "queued" when another Argo CD operation of the
// environment held the sync back and the API queued it (#686).
func (e *Engine) ScaleAnswer(ctx context.Context, project, environment, app string, replicas int) (string, error) {
	var answer struct {
		Status string `json:"status"`
	}
	path := "/api/v1/projects/" + url.PathEscape(project) + "/scale"
	body := map[string]any{"environment": environment, "app": app, "replicas": replicas}
	if err := e.json(ctx, http.MethodPost, path, idempotencyKey(), body, &answer); err != nil {
		return "", err
	}
	return answer.Status, nil
}

// Autoscale saves an autoscaling range for an app, with CPU and memory
// utilization targets in percent.
func (e *Engine) Autoscale(ctx context.Context, project, environment, app string, minReplicas, maxReplicas, cpu, memory int) error {
	path := "/api/v1/projects/" + url.PathEscape(project) + "/scale"
	body := map[string]any{"environment": environment, "app": app, "min": minReplicas, "max": maxReplicas, "cpu": cpu, "memory": memory}
	return e.json(ctx, http.MethodPost, path, idempotencyKey(), body, nil)
}

// MetricSeries is the answer of the metrics endpoint for one signal.
type MetricSeries struct {
	Status string `json:"status"`
	Data   []struct {
		T int64   `json:"t"`
		V float64 `json:"v"`
	} `json:"data"`
	CollectingHint string `json:"collecting_hint"`
}

// Metric reads one signal of a project over a range.
func (e *Engine) Metric(ctx context.Context, project, signal, rng string) (MetricSeries, error) {
	var series MetricSeries
	path := "/api/v1/projects/" + url.PathEscape(project) + "/metrics?signal=" + url.QueryEscape(signal) + "&range=" + url.QueryEscape(rng)
	err := e.json(ctx, http.MethodGet, path, nil, nil, &series)
	return series, err
}

// LogStreamHas opens the runtime log stream of a project and reports whether a
// line carrying needle arrived before ctx ended or the server closed the
// stream.
func (e *Engine) LogStreamHas(ctx context.Context, project, environment, since, needle string) (bool, error) {
	path := "/api/v1/projects/" + url.PathEscape(project) + "/logs/stream?env=" + url.QueryEscape(environment) + "&since=" + url.QueryEscape(since)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.base+path, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+e.token)
	// A stream outlives the client's request timeout; ctx bounds it instead.
	streaming := &http.Client{Transport: e.client.Transport}
	resp, err := streaming.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		return false, fmt.Errorf("GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return false, fmt.Errorf("GET %s answered HTTP %d: %s", path, resp.StatusCode, truncate(string(raw), 400))
	}
	return StreamHasLine(ctx, resp.Body, needle)
}

// LogStreamLookback is the since= of a log stream that looks for a line logged at sent: the time
// since then, rounded up to the second, and 30 s more for the clocks of the host, the node and the
// API. The stream pages forward from the start of its window, 500 lines a poll, so a window
// of minutes spends a short stream on the lines the app logged before (on staging, 2026-12-31, a
// 20 s stream delivered 4500 lines); one that starts just before the request reaches the line at once.
func LogStreamLookback(sent, now time.Time) string {
	elapsed := now.Sub(sent)
	seconds := int64(elapsed / time.Second)
	if elapsed%time.Second > 0 {
		seconds++
	}
	return fmt.Sprintf("%ds", seconds+30)
}

// StreamHasLine reads a server-sent event stream until a line carries needle.
// It reports false when the stream ends, or ctx does, without one.
func StreamHasLine(ctx context.Context, stream io.Reader, needle string) (bool, error) {
	scanner := bufio.NewScanner(stream)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), needle) {
			return true, nil
		}
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		return false, fmt.Errorf("read the event stream: %w", err)
	}
	return false, nil
}

// ProbeAnswer is what the probe app says about one variable.
type ProbeAnswer struct {
	Present bool    `json:"present"`
	SHA256  *string `json:"sha256"`
}

// ProbeVariable asks the deployed probe app about a variable.
func ProbeVariable(ctx context.Context, client *http.Client, appURL, name string) (ProbeAnswer, error) {
	var answer ProbeAnswer
	status, raw, err := getApp(ctx, client, strings.TrimRight(appURL, "/")+"/env/"+url.PathEscape(name))
	if err != nil {
		return answer, err
	}
	if status != http.StatusOK {
		return answer, fmt.Errorf("GET /env/%s on the app answered HTTP %d", name, status)
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return answer, fmt.Errorf("GET /env/%s on the app: the answer is not JSON: %w", name, err)
	}
	return answer, nil
}

// envProbeMark is the field every JSON answer of the probe app carries
// (fixtures/env-probe/server.js), so a journey tells it from an answer the edge gave in its
// place. It is in the body, not a header: the staging edge's CloudFront drops the origin's own
// response headers (#2022).
const envProbeMark = "env_probe"

// answeredByTheProbe reports whether body is a JSON answer of the probe app.
func answeredByTheProbe(body []byte) bool {
	var answer map[string]any
	if json.Unmarshal(body, &answer) != nil {
		return false
	}
	return answer[envProbeMark] == "answered"
}

// AppReply is one answer to a request for the deployed app.
type AppReply struct {
	Status  int
	FromApp bool
	Body    string
}

// String reads the answer as the status, who gave it, and the first line of its body.
func (a AppReply) String() string {
	from := "the edge"
	if a.FromApp {
		from = "the app"
	}
	body, _, _ := strings.Cut(strings.TrimSpace(a.Body), "\n")
	if len(body) > 200 {
		body = body[:200]
	}
	return fmt.Sprintf("HTTP %d from %s: %s", a.Status, from, body)
}

// EdgeAnswerLine is the log line of an answer the edge gave in the app's place after the
// release went active: EDGE-<status>-AFTER-ACTIVE, the time, the request and the answer.
func EdgeAnswerLine(at time.Time, pathAndQuery string, answer AppReply) string {
	return fmt.Sprintf("EDGE-%d-AFTER-ACTIVE at %s GET %s: %s", answer.Status, at.UTC().Format("2006-01-02T15:04:05.000Z"), pathAndQuery, answer)
}

// AppAnswer requests a path of the deployed app and returns the answer, with whether the
// probe app gave it or the edge did in its place.
func AppAnswer(ctx context.Context, client *http.Client, appURL, pathAndQuery string) (AppReply, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(appURL, "/")+pathAndQuery, nil)
	if err != nil {
		return AppReply{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return AppReply{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return AppReply{Status: resp.StatusCode, FromApp: answeredByTheProbe(raw), Body: string(raw)}, err
}

// CallApp requests a path of the deployed app and returns the status.
func CallApp(ctx context.Context, client *http.Client, appURL, pathAndQuery string) (int, error) {
	status, _, err := getApp(ctx, client, strings.TrimRight(appURL, "/")+pathAndQuery)
	return status, err
}

// BurstApp sends n GETs of pathAndQuery to the app from workers goroutines at once and
// counts the statuses. A transport error ends it: a refusal for the rate is a status, not a
// failed connection.
func BurstApp(ctx context.Context, client *http.Client, appURL, pathAndQuery string, n, workers int) (map[int]int, error) {
	target := strings.TrimRight(appURL, "/") + pathAndQuery
	client = keepConnectionPerWorker(client, workers)
	defer client.CloseIdleConnections()
	jobs := make(chan struct{}, n)
	for range n {
		jobs <- struct{}{}
	}
	close(jobs)
	var (
		mu       sync.Mutex
		statuses = map[int]int{}
		firstErr error
		wg       sync.WaitGroup
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
				status, _, err := getApp(ctx, client, target)
				mu.Lock()
				if err != nil && firstErr == nil {
					firstErr = err
				}
				if err == nil {
					statuses[status]++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return statuses, fmt.Errorf("burst to %s: %w", target, firstErr)
	}
	return statuses, nil
}

// keepConnectionPerWorker returns a copy of client whose transport keeps one connection for
// each of workers. The default transport keeps two per host, so the other workers open
// a new TLS connection for nearly every request, and on a loaded host the burst never
// reaches the rate a rate limit refuses (staging, 09ff36b: 162 a second).
func keepConnectionPerWorker(client *http.Client, workers int) *http.Client {
	base, ok := client.Transport.(*http.Transport)
	if client.Transport == nil {
		base, ok = http.DefaultTransport.(*http.Transport)
	}
	if !ok {
		return client
	}
	transport := base.Clone()
	transport.MaxIdleConnsPerHost = workers
	// No more connections than workers: a dial that loses the race to a freed connection
	// would otherwise be closed for want of an idle slot.
	transport.MaxConnsPerHost = workers
	if transport.MaxIdleConns != 0 && transport.MaxIdleConns < workers {
		transport.MaxIdleConns = workers
	}
	copied := *client
	copied.Transport = transport
	return &copied
}

func getApp(ctx context.Context, client *http.Client, target string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, err
}

// allowedImagePrefix finds the prefix in a registry policy's CEL rule,
// `c.image.startsWith("<prefix>")`, with either quote.
var allowedImagePrefix = regexp.MustCompile(`image\.startsWith\(["']([^"']+)["']\)`)

// AllowedImagePrefix returns the image prefix a cell's registry policy admits, from the
// policy's CEL expression; "" when the expression names none.
func AllowedImagePrefix(expression string) string {
	if m := allowedImagePrefix.FindStringSubmatch(expression); m != nil {
		return m[1]
	}
	return ""
}

// Kubectl runs kubectl with args and returns its standard output.
type Kubectl func(ctx context.Context, args ...string) (string, error)

// HostKubectl runs the kubectl on PATH, with the caller's kubeconfig.
func HostKubectl(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "kubectl", args...) //nolint:gosec // the arguments are the journey's own: a context, a namespace and a Rollout name
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, truncate(strings.TrimSpace(stderr.String()), 300))
	}
	return strings.TrimSpace(string(out)), nil
}

// CellContexts are the kubectl contexts CellContextsEnv names.
func CellContexts() []string {
	return strings.Fields(os.Getenv(CellContextsEnv))
}

// RolloutReplicas reads spec.replicas of a Rollout from the first cell that
// has it, and says which cell that was.
func RolloutReplicas(ctx context.Context, kubectl Kubectl, cells []string, namespace, name string) (replicas int, cell string, err error) {
	if len(cells) == 0 {
		return 0, "", fmt.Errorf("no cell context to read the Rollout from: set %s to the kubectl contexts of the cells", CellContextsEnv)
	}
	var failures []string
	for _, candidate := range cells {
		out, err := kubectl(ctx, "--context", candidate, "-n", namespace, "get", "rollouts.argoproj.io", name, "-o", "jsonpath={.spec.replicas}")
		if err != nil {
			failures = append(failures, candidate+": "+err.Error())
			continue
		}
		replicas, convErr := strconv.Atoi(strings.TrimSpace(out))
		if convErr != nil {
			failures = append(failures, fmt.Sprintf("%s: spec.replicas is %q", candidate, out))
			continue
		}
		return replicas, candidate, nil
	}
	return 0, "", fmt.Errorf("no cell has the Rollout %s/%s: %s", namespace, name, strings.Join(failures, "; "))
}

// HPAState is what an HPA says about the metrics it scales on.
type HPAState struct {
	// Metrics are the resource metrics of the spec, such as cpu and memory.
	Metrics []string
	// ScalingActive is the HPA's own condition: true once it computes a
	// replica count from its metrics.
	ScalingActive bool
	// Reason is the reason of that condition, such as ValidMetricFound or
	// FailedGetResourceMetric.
	Reason string
	Cell   string
}

// HPAStatus reads an HPA from the first cell that has it.
func HPAStatus(ctx context.Context, kubectl Kubectl, cells []string, namespace, name string) (HPAState, error) {
	if len(cells) == 0 {
		return HPAState{}, fmt.Errorf("no cell context to read the HPA from: set %s to the kubectl contexts of the cells", CellContextsEnv)
	}
	const condition = `{.status.conditions[?(@.type=="ScalingActive")]`
	jsonpath := "jsonpath={.spec.metrics[*].resource.name}|" + condition + ".status}|" + condition + ".reason}"
	var failures []string
	for _, candidate := range cells {
		out, err := kubectl(ctx, "--context", candidate, "-n", namespace, "get", "horizontalpodautoscalers.autoscaling", name, "-o", jsonpath)
		if err != nil {
			failures = append(failures, candidate+": "+err.Error())
			continue
		}
		fields := strings.Split(strings.TrimSpace(out), "|")
		if len(fields) != 3 {
			failures = append(failures, fmt.Sprintf("%s: unexpected answer %q", candidate, out))
			continue
		}
		return HPAState{
			Metrics:       strings.Fields(fields[0]),
			ScalingActive: fields[1] == "True",
			Reason:        fields[2],
			Cell:          candidate,
		}, nil
	}
	return HPAState{}, fmt.Errorf("no cell has the HPA %s/%s: %s", namespace, name, strings.Join(failures, "; "))
}

func idempotencyKey() map[string]string {
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	return map[string]string{"Idempotency-Key": hex.EncodeToString(raw)}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// DatabaseEntryEnv names the platform's database entry as host:port, the address a
// customer's app opens its database connections to. Empty where the environment has no
// public database entry.
const DatabaseEntryEnv = "LOOP_RUNTIME_DOGFOOD_DATABASE_ENTRY"

// DialAnswer is what the probe app's /dial route says about one connection it tried.
type DialAnswer struct {
	Connected bool    `json:"connected"`
	Error     *string `json:"error"`
	MS        int     `json:"ms"`
}

// TimedOut reports a connection the network dropped, the way a NetworkPolicy refuses one,
// as opposed to one a host answered and refused.
func (a DialAnswer) TimedOut() bool {
	return !a.Connected && a.Error != nil && *a.Error == "ETIMEDOUT"
}

func (a DialAnswer) String() string {
	if a.Connected {
		return fmt.Sprintf("connected in %d ms", a.MS)
	}
	reason := "no error code"
	if a.Error != nil {
		reason = *a.Error
	}
	return fmt.Sprintf("not connected (%s) after %d ms", reason, a.MS)
}

// ProbeDial asks the probe app to open a connection to host:port from inside its pod, with
// a TLS handshake when useTLS is set, and returns what it saw.
func ProbeDial(ctx context.Context, client *http.Client, appURL, host string, port int, useTLS bool) (DialAnswer, error) {
	var answer DialAnswer
	query := url.Values{"host": {host}, "port": {strconv.Itoa(port)}}
	if useTLS {
		query.Set("tls", "1")
	}
	status, raw, err := getApp(ctx, client, strings.TrimRight(appURL, "/")+"/dial?"+query.Encode())
	if err != nil {
		return answer, err
	}
	if status != http.StatusOK {
		return answer, fmt.Errorf("GET /dial for %s:%d on the app answered HTTP %d", host, port, status)
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return answer, fmt.Errorf("GET /dial for %s:%d on the app: the answer is not JSON: %w", host, port, err)
	}
	return answer, nil
}

// DialTarget is one host:port ProbeDials asks the probe app to open.
type DialTarget struct {
	Host   string
	Port   int
	UseTLS bool
}

// ProbeDials asks the probe app to dial every target at once and returns the answers in the
// order of targets. A dial the network drops takes the app's whole connect timeout, 5 s, so
// four of them one after another took 20 s of a step and side by side take 5.
func ProbeDials(ctx context.Context, client *http.Client, appURL string, targets []DialTarget) ([]DialAnswer, error) {
	answers := make([]DialAnswer, len(targets))
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i], errs[i] = ProbeDial(ctx, client, appURL, target.Host, target.Port, target.UseTLS)
		}()
	}
	wg.Wait()
	return answers, errors.Join(errs...)
}

// SplitHostPort reads a host:port value, such as DatabaseEntryEnv's.
func SplitHostPort(value string) (string, int, error) {
	host, rawPort, err := net.SplitHostPort(value)
	if err != nil {
		return "", 0, err
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("%q has no valid port", value)
	}
	return host, port, nil
}

// ClusterNodeAddress returns the internal address of the first node of a cluster: an
// address in the VPC that no tenant app may reach.
func ClusterNodeAddress(ctx context.Context, kubectl Kubectl, kubeContext string) (string, error) {
	out, err := kubectl(ctx, "--context", kubeContext, "get", "nodes", "-o",
		`jsonpath={.items[0].status.addresses[?(@.type=="InternalIP")].address}`)
	if err != nil {
		return "", err
	}
	address := strings.TrimSpace(out)
	if net.ParseIP(address) == nil {
		return "", fmt.Errorf("the first node of %s has no internal address: %q", kubeContext, address)
	}
	return address, nil
}

// ServiceNodePort returns the node port a Service publishes for one of its ports.
func ServiceNodePort(ctx context.Context, kubectl Kubectl, kubeContext, namespace, service string, port int) (int, error) {
	out, err := kubectl(ctx, "--context", kubeContext, "-n", namespace, "get", "service", service, "-o",
		fmt.Sprintf("jsonpath={.spec.ports[?(@.port==%d)].nodePort}", port))
	if err != nil {
		return 0, err
	}
	nodePort, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || nodePort == 0 {
		return 0, fmt.Errorf("service %s/%s on %s publishes no node port for %d: %q", namespace, service, kubeContext, port, out)
	}
	return nodePort, nil
}

// PoolerTargetEnv says where the tenant database pooler sits inside the network, the address
// the app lifecycle journey checks a tenant app cannot reach. "traefik-node-port" is the node
// port Traefik publishes the pooler on, at a node of the cluster (staging). "pooler-pod" is the
// address of a pooler pod, which on the VPC CNI is an address in the VPC (preprod, where
// Traefik publishes no database port).
const PoolerTargetEnv = "LOOP_RUNTIME_DOGFOOD_POOLER_TARGET"

// tenantPoolerName is the Service of the tenant pooler, and its EndpointSlices' label value.
const tenantPoolerName = "tenant-postgres-1-pooler"

// PoolerAddress returns the host and port where target (the value of PoolerTargetEnv) finds
// the tenant pooler on kubeContext.
func PoolerAddress(ctx context.Context, kubectl Kubectl, kubeContext, target string) (string, int, error) {
	switch target {
	case "traefik-node-port":
		node, err := ClusterNodeAddress(ctx, kubectl, kubeContext)
		if err != nil {
			return "", 0, err
		}
		port, err := ServiceNodePort(ctx, kubectl, kubeContext, "traefik", "traefik", 5432)
		if err != nil {
			return "", 0, err
		}
		return node, port, nil
	case "pooler-pod":
		out, err := kubectl(ctx, "--context", kubeContext, "-n", tenantDatabasesNamespace, "get", "endpointslices",
			"-l", "kubernetes.io/service-name="+tenantPoolerName, "-o",
			`jsonpath={.items[0].ports[0].port}{range .items[*].endpoints[*]} {.addresses[0]}{end}`)
		if err != nil {
			return "", 0, err
		}
		fields := strings.Fields(out)
		if len(fields) < 2 {
			return "", 0, fmt.Errorf("the pooler %s/%s on %s has no pod address: %q", tenantDatabasesNamespace, tenantPoolerName, kubeContext, out)
		}
		port, err := strconv.Atoi(fields[0])
		if err != nil || port < 1 || port > 65535 {
			return "", 0, fmt.Errorf("the pooler %s/%s on %s has no valid port: %q", tenantDatabasesNamespace, tenantPoolerName, kubeContext, out)
		}
		if net.ParseIP(fields[1]) == nil {
			return "", 0, fmt.Errorf("the pooler %s/%s on %s has no valid pod address: %q", tenantDatabasesNamespace, tenantPoolerName, kubeContext, out)
		}
		return fields[1], port, nil
	default:
		return "", 0, fmt.Errorf("%s is %q: it must be traefik-node-port or pooler-pod", PoolerTargetEnv, target)
	}
}

// ProbeFill asks the probe app to write mb MiB to its /tmp and returns the pod that took
// the request. The app answers before it writes.
func ProbeFill(ctx context.Context, client *http.Client, appURL string, mb int) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(appURL, "/")+"/fill?mb="+strconv.Itoa(mb), nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusAccepted {
		return "", fmt.Errorf("POST /fill on the app answered HTTP %d: %s", resp.StatusCode, truncate(string(raw), 200))
	}
	var answer struct {
		Pod string `json:"pod"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil || answer.Pod == "" {
		return "", fmt.Errorf("POST /fill on the app: no pod in the answer %q", truncate(string(raw), 200))
	}
	return answer.Pod, nil
}

// PodState is what the journey reads of one pod.
type PodState struct {
	Name     string
	Phase    string
	Reason   string
	Message  string
	Node     string
	Restarts int
	// PriorityClass is the pod's spec.priorityClassName.
	PriorityClass string
}

// AppPods lists the pods of an app (label app=<name>) in a namespace of one cell.
func AppPods(ctx context.Context, kubectl Kubectl, cell, namespace, app string) ([]PodState, error) {
	out, err := kubectl(ctx, "--context", cell, "-n", namespace, "get", "pods", "-l", "app="+app, "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				NodeName          string `json:"nodeName"`
				PriorityClassName string `json:"priorityClassName"`
			} `json:"spec"`
			Status struct {
				Phase             string `json:"phase"`
				Reason            string `json:"reason"`
				Message           string `json:"message"`
				ContainerStatuses []struct {
					RestartCount int `json:"restartCount"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("pods of %s in %s on %s: %w", app, namespace, cell, err)
	}
	pods := make([]PodState, 0, len(list.Items))
	for _, item := range list.Items {
		pod := PodState{
			Name: item.Metadata.Name, Phase: item.Status.Phase, Reason: item.Status.Reason,
			Message: item.Status.Message, Node: item.Spec.NodeName,
			PriorityClass: item.Spec.PriorityClassName,
		}
		for _, c := range item.Status.ContainerStatuses {
			pod.Restarts += c.RestartCount
		}
		pods = append(pods, pod)
	}
	return pods, nil
}

// TenantPriorityClass returns the PriorityClass a tenant's app pods run at: the class of the
// plan on its Tenant CR, in the core cluster (getloopscale/loop-runtime#682).
func TenantPriorityClass(ctx context.Context, kubectl Kubectl, coreContext, tenantID string) (string, error) {
	out, err := kubectl(ctx, "--context", coreContext, "-n", "loop-runtime-system", "get",
		"tenants.runtime.getloopscale.com", tenantID, "-o", "jsonpath={.spec.plan}")
	if err != nil {
		return "", err
	}
	plan := strings.TrimSpace(out)
	if plan == "" {
		return "", fmt.Errorf("the Tenant CR %s has no plan", tenantID)
	}
	return apiv1.PlanTier(plan).PriorityClass().Name, nil
}

// EvictedForDisk reports a pod the kubelet evicted because it used more disk than declared:
// a scratch volume past its sizeLimit or a container past its ephemeral storage limit.
func (p PodState) EvictedForDisk() bool {
	return p.Phase == "Failed" && p.Reason == "Evicted" &&
		(strings.Contains(p.Message, "exceeds the limit") || strings.Contains(p.Message, "ephemeral-storage") ||
			strings.Contains(p.Message, "ephemeral local storage"))
}

// CanaryPausePercentEnv names the share of the plans' canary pauses the platform under test
// renders (the API's LOOP_RUNTIME_CANARY_PAUSE_PERCENT): 100 on preprod, less on staging.
const CanaryPausePercentEnv = "LOOP_RUNTIME_DOGFOOD_CANARY_PAUSE_PERCENT"

// planCanaryPauses are the pauses the plans' canary steps declare at 100%
// (api/internal/manifests canaryStepsForPlan).
var planCanaryPauses = []time.Duration{30 * time.Second, 60 * time.Second}

// CanaryStep is one step of a Rollout's canary strategy.
type CanaryStep struct {
	Weight   *int
	Pause    time.Duration
	IsPause  bool
	Analysis bool
}

// RolloutCanarySteps reads the canary steps of a Rollout on a cell.
func RolloutCanarySteps(ctx context.Context, kubectl Kubectl, cell, namespace, name string) ([]CanaryStep, error) {
	out, err := kubectl(ctx, "--context", cell, "-n", namespace, "get", "rollouts.argoproj.io", name, "-o", "jsonpath={.spec.strategy.canary.steps}")
	if err != nil {
		return nil, err
	}
	return ParseCanarySteps([]byte(out))
}

// ParseCanarySteps reads the JSON of a Rollout's spec.strategy.canary.steps.
func ParseCanarySteps(raw []byte) ([]CanaryStep, error) {
	var steps []struct {
		SetWeight *int `json:"setWeight"`
		Pause     *struct {
			Duration string `json:"duration"`
		} `json:"pause"`
		Analysis json.RawMessage `json:"analysis"`
	}
	if err := json.Unmarshal(raw, &steps); err != nil {
		return nil, fmt.Errorf("the canary steps are not JSON: %w", err)
	}
	parsed := make([]CanaryStep, len(steps))
	for i, s := range steps {
		parsed[i] = CanaryStep{Weight: s.SetWeight, Analysis: len(s.Analysis) > 0}
		if s.Pause != nil {
			d, err := time.ParseDuration(s.Pause.Duration)
			if err != nil {
				return nil, fmt.Errorf("canary step %d pauses %q, not a duration: %w", i+1, s.Pause.Duration, err)
			}
			parsed[i].Pause, parsed[i].IsPause = d, true
		}
	}
	return parsed, nil
}

// RolloutSample is one read of a Rollout's canary: when the journey read it, the hash of the
// pod template it rolls out (status.currentPodHash) and the index of its current step
// (status.currentStepIndex), which equals the number of steps once the canary is done.
type RolloutSample struct {
	At        time.Time
	PodHash   string
	StepIndex int
}

// ParseRolloutSample reads the status of a kubectl get rollouts.argoproj.io -o json. A
// Rollout without a current step, as before its first reconcile, is at step 0.
func ParseRolloutSample(raw []byte, at time.Time) (RolloutSample, error) {
	var rollout struct {
		Status struct {
			CurrentPodHash   string `json:"currentPodHash"`
			CurrentStepIndex *int   `json:"currentStepIndex"`
		} `json:"status"`
	}
	if err := json.Unmarshal(raw, &rollout); err != nil {
		return RolloutSample{}, fmt.Errorf("the Rollout is not JSON: %w", err)
	}
	sample := RolloutSample{At: at, PodHash: rollout.Status.CurrentPodHash}
	if rollout.Status.CurrentStepIndex != nil {
		sample.StepIndex = *rollout.Status.CurrentStepIndex
	}
	return sample, nil
}

// CanaryCompletions reads, from the samples of a Rollout, when each step of the canary of a
// revision other than from completed: the first read of that revision past the step, by step
// number from 1. A step completes between that read and the one before it, so the times are
// as fine as the reads are close. It fails unless the canary reached its last step.
//
// The Rollout's status is the record of its progress. Its RolloutStepCompleted Events are
// not: Kubernetes Events are best effort, and client-go's spam filter keeps 25 events of an
// object and drops the rest without a word (#1962).
func CanaryCompletions(samples []RolloutSample, from string, steps int) (map[int]time.Time, error) {
	completions := map[int]time.Time{}
	reached := -1
	for _, s := range samples {
		if s.PodHash == "" || s.PodHash == from {
			continue
		}
		reached = max(reached, s.StepIndex)
		for n := 1; n <= min(s.StepIndex, steps); n++ {
			if _, ok := completions[n]; !ok {
				completions[n] = s.At
			}
		}
	}
	if reached < 0 {
		return completions, fmt.Errorf("no read of the Rollout shows a revision other than %s", from)
	}
	if reached < steps {
		return completions, fmt.Errorf("the canary is at %d of %d steps", reached, steps)
	}
	return completions, nil
}

// KubectlStream starts kubectl with args and returns its standard output as kubectl writes
// it, and a wait for its exit. Cancelling ctx stops it.
type KubectlStream func(ctx context.Context, args ...string) (io.ReadCloser, func() error, error)

// HostKubectlStream runs kubectl on the host, as HostKubectl does, without waiting for it to
// end: for kubectl get --watch.
func HostKubectlStream(ctx context.Context, args ...string) (io.ReadCloser, func() error, error) {
	cmd := exec.CommandContext(ctx, "kubectl", args...) //nolint:gosec // the arguments are the journey's own: a context, a namespace and a Rollout name
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("kubectl %s: %w", strings.Join(args, " "), err)
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("kubectl %s: %w", strings.Join(args, " "), err)
	}
	wait := func() error {
		if err := cmd.Wait(); err != nil {
			return fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, truncate(strings.TrimSpace(stderr.String()), 300))
		}
		return nil
	}
	return out, wait, nil
}

// CanaryWatch follows a Rollout until the canary of a new revision reaches its last step.
type CanaryWatch struct {
	done        chan struct{}
	completions map[int]time.Time
	err         error
}

// watchRestartPause is how long a watch that ended waits before it watches again.
const watchRestartPause = time.Second

// WatchRolloutCanary follows Rollout namespace/name on cell with one kubectl get --watch,
// from now, until a revision other than the one it first reads reaches the last of steps
// steps, or ctx ends. Each version of the Rollout the API server writes reaches it as it
// is written, so a step's time is the time its version arrived, and one process serves the
// whole canary: the host is not asked for a kubectl a read. A watch the server closes is
// started again. Start it before the deploy: only what it reads counts.
func WatchRolloutCanary(ctx context.Context, kubectl KubectlStream, cell, namespace, name string, steps int) *CanaryWatch {
	w := &CanaryWatch{done: make(chan struct{})}
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		defer close(w.done)
		defer cancel()
		var samples []RolloutSample
		from, first := "", true
		var lastErr error
		for {
			out, wait, err := kubectl(ctx, "--context", cell, "-n", namespace, "get", "rollouts.argoproj.io", name, "--watch", "-o", "json")
			if err == nil {
				decoder := json.NewDecoder(out)
				for {
					var raw json.RawMessage
					if err = decoder.Decode(&raw); err != nil {
						break
					}
					s, perr := ParseRolloutSample(raw, time.Now())
					if perr != nil {
						err = perr
						break
					}
					if first {
						from, first = s.PodHash, false
					}
					samples = append(samples, s)
					if s.PodHash != from && s.StepIndex >= steps {
						w.completions, w.err = CanaryCompletions(samples, from, steps)
						cancel()
						_ = out.Close()
						_ = wait()
						return
					}
				}
				_ = out.Close()
				if werr := wait(); werr != nil && ctx.Err() == nil {
					err = werr
				}
			}
			if err != nil && !errors.Is(err, io.EOF) {
				lastErr = err
			}
			select {
			case <-ctx.Done():
				w.completions, w.err = CanaryCompletions(samples, from, steps)
				if w.err == nil {
					w.err = ctx.Err()
				}
				w.err = fmt.Errorf("Rollout %s/%s on %s: %w", namespace, name, cell, w.err)
				if lastErr != nil {
					w.err = fmt.Errorf("%w; the watch last ended with: %v", w.err, lastErr)
				}
				return
			case <-time.After(watchRestartPause):
			}
		}
	}()
	return w
}

// Wait returns the completions of the canary's steps once the watch ends.
func (w *CanaryWatch) Wait() (map[int]time.Time, error) {
	<-w.done
	return w.completions, w.err
}

// CheckCanaryPauses checks a canary paused as the platform renders it at percent of the
// plans' pauses: each declared pause is a plan pause scaled to percent, and the time from the
// step before a pause to the pause's own completion is that pause, give or take the
// controller's reconcile and the time a version of the Rollout takes to reach the watch.
// Every step must have completed.
func CheckCanaryPauses(steps []CanaryStep, completions map[int]time.Time, percent int) error {
	allowed := map[time.Duration]bool{}
	for _, d := range planCanaryPauses {
		seconds := max((int(d.Seconds())*percent+99)/100, 1)
		allowed[time.Duration(seconds)*time.Second] = true
	}
	var problems []string
	pauses := 0
	for i, step := range steps {
		n := i + 1
		if _, ok := completions[n]; !ok {
			problems = append(problems, fmt.Sprintf("step %d/%d has not completed", n, len(steps)))
			continue
		}
		if !step.IsPause {
			continue
		}
		pauses++
		if !allowed[step.Pause] {
			problems = append(problems, fmt.Sprintf("step %d pauses %s, not a plan pause at %d%% (%v)", n, step.Pause, percent, keys(allowed)))
		}
		if n == 1 {
			continue
		}
		before, ok := completions[n-1]
		if !ok {
			continue
		}
		took := completions[n].Sub(before)
		// The watch sees each version as written; the controller resumes a pause on its own requeue.
		low, high := step.Pause-time.Second, step.Pause+10*time.Second+step.Pause/4
		if took < low || took > high {
			problems = append(problems, fmt.Sprintf("step %d declares a %s pause and took %s after step %d, outside %s to %s", n, step.Pause, took, n-1, low, high))
		}
	}
	if pauses == 0 {
		problems = append(problems, "the canary has no pause step")
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

func keys(set map[time.Duration]bool) []time.Duration {
	out := make([]time.Duration, 0, len(set))
	for d := range set {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// The cells' rate limit (infra/helm/traefik/middlewares.yaml): each Traefik pod admits a
// client 100 requests a second after a burst of 200, with counters of its own.
const (
	rateLimitAverage = 100
	rateLimitBurst   = 200
)

// RateLimitPods counts the running Traefik pods of a cell. Each keeps its own rate-limit
// counters, so one client is refused only past pods times the limit.
func RateLimitPods(ctx context.Context, kubectl Kubectl, cell string) (int, error) {
	out, err := kubectl(ctx, "--context", cell, "-n", "traefik", "get", "pods",
		"-l", "app.kubernetes.io/name=traefik", "--field-selector", "status.phase=Running", "-o", "name")
	if err != nil {
		return 0, err
	}
	pods := len(strings.Fields(out))
	if pods == 0 {
		return 0, fmt.Errorf("no Traefik pod runs on %s", cell)
	}
	return pods, nil
}

// RateLimitProbeRate is the rate a client must send at for a round of requests to spend the
// burst of every Traefik pod of a cell and be refused: twice the pods' combined average, so
// each pod runs a deficit of 100 a second, and 1000 requests spread over 2 pods exhaust its
// burst within the round.
func RateLimitProbeRate(pods int) float64 {
	return float64(2 * pods * rateLimitAverage)
}

// RateLimitProbeMaxWorkers caps the requests a rate-limit probe keeps in flight. The probe
// proves the limiter, not the host's capacity: on 915a7b197 rounds of 512 and 1024 workers
// through the aws-emulator's load balancer slowed every other journey and answered 502
// (#1948), while 256 workers reached 289 a second and met the limit on 99025161e.
const RateLimitProbeMaxWorkers = 256

// NextBurstWorkers is the concurrency of the next round of a rate-limit probe. A round that
// stayed under the rate the limit needs doubles the workers, up to RateLimitProbeMaxWorkers:
// on a loaded host each request takes longer, and more requests in flight keep the rate at
// which they reach Traefik, which counts arrivals, not answers.
func NextBurstWorkers(workers int, rate, needed float64) int {
	if rate >= needed {
		return workers
	}
	return min(2*workers, RateLimitProbeMaxWorkers)
}
