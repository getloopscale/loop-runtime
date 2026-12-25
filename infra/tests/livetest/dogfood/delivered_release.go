// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// The promote, preview and domain journey (journey_promote_preview_domain_live_test.go) reads
// what the cell operator was asked to run for an environment: the EnvironmentRelease the
// delivery agent wrote in the environment's namespace, and the render its snapshot carries. A
// promote has to deliver the target environment's own render of the source's build; a domain
// change has to deliver the same release with the domain's routes added or taken away. These
// are the reads and the comparisons, kept apart from Ginkgo so delivered_release_test.go covers
// them without staging. A read that fails is an error, never an empty render: a check that could
// not look must not pass.

const (
	// environmentReleaseResource is the resource kubectl reads the one EnvironmentRelease of an
	// environment by, named cellReleaseName.
	environmentReleaseResource = "environmentreleases.runtime.getloopscale.com"

	// renderEnvironmentLabel, renderBuildAnnotation and renderDomainAnnotation are the label and
	// annotations the API's renderer puts on the objects of a snapshot
	// (api/internal/manifests/testdata/cell-snapshot).
	renderEnvironmentLabel = "runtime.getloopscale.com/environment"
	renderBuildAnnotation  = "runtime.getloopscale.com/build-id"
	renderDomainAnnotation = "runtime.getloopscale.com/custom-domain"
)

// routeHost is a host an IngressRoute rule matches.
var routeHost = regexp.MustCompile("Host\\(`([^`]+)`\\)")

// Render is what a delivery revision asks a cell to run, each field sorted and without
// repetitions: the namespaces and environment labels of its objects, the hosts its routes
// match, the images and builds of its Deployments, and the custom domains it routes.
type Render struct {
	Namespaces    []string
	Environments  []string
	Hosts         []string
	Images        []string
	BuildIDs      []string
	CustomDomains []string
}

// DeliveredRelease is the EnvironmentRelease of one environment on its cell.
type DeliveredRelease struct {
	Revision           int64
	ObservedRevision   int64
	Generation         int64
	ObservedGeneration int64
	Ready              bool
	Render             Render
}

// Settled reports whether the operator computed its status for the release as it is now and
// reports it Ready.
func (r DeliveredRelease) Settled() bool {
	return r.Ready && r.ObservedRevision == r.Revision && r.ObservedGeneration == r.Generation
}

// DecodeRender reads the snapshot of a delivery revision. A snapshot with no schema version or
// no object, or an object without a manifest, is an error.
func DecodeRender(snapshot []byte) (Render, error) {
	var s struct {
		SchemaVersion int `json:"schemaVersion"`
		Objects       []struct {
			Manifest *renderedObject `json:"manifest"`
		} `json:"objects"`
	}
	if err := json.Unmarshal(snapshot, &s); err != nil {
		return Render{}, fmt.Errorf("the snapshot is not JSON: %w", err)
	}
	if s.SchemaVersion < 1 {
		return Render{}, errors.New("the snapshot has no schema version")
	}
	if len(s.Objects) == 0 {
		return Render{}, errors.New("the snapshot has no object")
	}
	var r Render
	for i, o := range s.Objects {
		m := o.Manifest
		if m == nil {
			return Render{}, fmt.Errorf("object %d of the snapshot has no manifest", i)
		}
		r.Namespaces = append(r.Namespaces, m.Metadata.Namespace)
		r.Environments = append(r.Environments, m.Metadata.Labels[renderEnvironmentLabel])
		if domain := m.Metadata.Annotations[renderDomainAnnotation]; domain != "" {
			r.CustomDomains = append(r.CustomDomains, domain)
		}
		switch m.Kind {
		case "Deployment":
			r.BuildIDs = append(r.BuildIDs, m.Metadata.Annotations[renderBuildAnnotation])
			for _, c := range m.Spec.Template.Spec.Containers {
				r.Images = append(r.Images, c.Image)
			}
		case "IngressRoute":
			for _, rule := range m.Spec.Routes {
				for _, match := range routeHost.FindAllStringSubmatch(rule.Match, -1) {
					r.Hosts = append(r.Hosts, match[1])
				}
			}
		}
	}
	for _, field := range []*[]string{&r.Namespaces, &r.Environments, &r.Hosts, &r.Images, &r.BuildIDs, &r.CustomDomains} {
		*field = sortedSet(*field)
	}
	return r, nil
}

// renderedObject is the part of a snapshot's manifest a Render reads.
type renderedObject struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Namespace   string            `json:"namespace"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		Template struct {
			Spec struct {
				Containers []struct {
					Image string `json:"image"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
		Routes []struct {
			Match string `json:"match"`
		} `json:"routes"`
	} `json:"spec"`
}

func sortedSet(values []string) []string {
	out := slices.Clone(values)
	sort.Strings(out)
	return slices.Compact(out)
}

// ParseDeliveredRelease reads the JSON of one EnvironmentRelease and the render of its snapshot.
func ParseDeliveredRelease(raw string) (DeliveredRelease, error) {
	var release struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Generation int64 `json:"generation"`
		} `json:"metadata"`
		Spec struct {
			Revision int64  `json:"revision"`
			Snapshot []byte `json:"snapshot"`
		} `json:"spec"`
		Status struct {
			ObservedRevision   int64 `json:"observedRevision"`
			ObservedGeneration int64 `json:"observedGeneration"`
			Conditions         []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(raw), &release); err != nil {
		return DeliveredRelease{}, fmt.Errorf("the EnvironmentRelease is not JSON: %w", err)
	}
	if release.Kind != "EnvironmentRelease" || release.Spec.Revision < 1 {
		return DeliveredRelease{}, fmt.Errorf("not an EnvironmentRelease with a revision: %s", truncate(raw, 200))
	}
	render, err := DecodeRender(release.Spec.Snapshot)
	if err != nil {
		return DeliveredRelease{}, fmt.Errorf("the EnvironmentRelease at revision %d: %w", release.Spec.Revision, err)
	}
	got := DeliveredRelease{
		Revision: release.Spec.Revision, ObservedRevision: release.Status.ObservedRevision,
		Generation: release.Metadata.Generation, ObservedGeneration: release.Status.ObservedGeneration,
		Render: render,
	}
	for _, c := range release.Status.Conditions {
		if c.Type == "Ready" {
			got.Ready = c.Status == "True"
		}
	}
	return got, nil
}

// ReadDeliveredRelease reads the EnvironmentRelease of the environment whose namespace is
// namespace, on cell.
func ReadDeliveredRelease(ctx context.Context, kubectl Kubectl, cell, namespace string) (DeliveredRelease, error) {
	out, err := kubectl(ctx, "--context", cell, "-n", namespace, "get", environmentReleaseResource, cellReleaseName, "-o", "json")
	if err != nil {
		return DeliveredRelease{}, fmt.Errorf("read the EnvironmentRelease of %s on %s: %w", namespace, cell, err)
	}
	return ParseDeliveredRelease(out)
}

// PromotedRenderProblems compares the render a promote delivered to the target environment
// with the source's, and names each way the target's is not the target's own render of the
// source's build: an object outside the target's namespace or labelled with another
// environment, an image or a build other than the source's, no route, or a host or a custom
// domain of the source. None means the promote recorded the target's render.
func PromotedRenderProblems(source, target Render, targetNamespace, targetEnvironment string) []string {
	var problems []string
	if len(source.Images) == 0 || len(source.Hosts) == 0 {
		problems = append(problems, fmt.Sprintf("the source renders no image or no route (%+v): there is nothing to compare the target with", source))
	}
	if !slices.Equal(target.Namespaces, []string{targetNamespace}) {
		problems = append(problems, fmt.Sprintf("the target's objects are in %v, want in %s alone", target.Namespaces, targetNamespace))
	}
	if !slices.Equal(target.Environments, []string{targetEnvironment}) {
		problems = append(problems, fmt.Sprintf("the target's objects are labelled environment %v, want %s alone", target.Environments, targetEnvironment))
	}
	if !slices.Equal(target.Images, source.Images) {
		problems = append(problems, fmt.Sprintf("the target runs %v, the source %v", target.Images, source.Images))
	}
	if !slices.Equal(target.BuildIDs, source.BuildIDs) {
		problems = append(problems, fmt.Sprintf("the target runs build %v, the source %v", target.BuildIDs, source.BuildIDs))
	}
	if len(target.Hosts) == 0 {
		problems = append(problems, "the target renders no route")
	}
	for _, host := range target.Hosts {
		if slices.Contains(source.Hosts, host) {
			problems = append(problems, "the target routes the source's host "+host)
		}
	}
	for _, domain := range target.CustomDomains {
		if slices.Contains(source.CustomDomains, domain) {
			problems = append(problems, "the target carries the source's custom domain "+domain)
		}
	}
	return problems
}

// DomainRenderProblems compares the render of a revision that attached (attached true) or
// removed domain with the render before it, and names each way it is not the same release with
// the domain's routes added or taken away: another namespace, image or build, a host of before
// that is gone, or the domain present or missing, as a route or as a custom domain.
func DomainRenderProblems(before, after Render, domain string, attached bool) []string {
	var problems []string
	if !slices.Equal(after.Namespaces, before.Namespaces) {
		problems = append(problems, fmt.Sprintf("the objects moved from %v to %v", before.Namespaces, after.Namespaces))
	}
	if !slices.Equal(after.Images, before.Images) {
		problems = append(problems, fmt.Sprintf("the image changed from %v to %v", before.Images, after.Images))
	}
	if !slices.Equal(after.BuildIDs, before.BuildIDs) {
		problems = append(problems, fmt.Sprintf("the build changed from %v to %v", before.BuildIDs, after.BuildIDs))
	}
	for _, host := range before.Hosts {
		if host != domain && !slices.Contains(after.Hosts, host) {
			problems = append(problems, "the route of "+host+" is gone")
		}
	}
	routed, carried := slices.Contains(after.Hosts, domain), slices.Contains(after.CustomDomains, domain)
	switch {
	case attached && !routed:
		problems = append(problems, "no route matches "+domain)
	case attached && !carried:
		problems = append(problems, "no object is marked as the custom domain "+domain)
	case !attached && routed:
		problems = append(problems, "a route still matches "+domain)
	case !attached && carried:
		problems = append(problems, "an object is still marked as the custom domain "+domain)
	}
	return problems
}

// DeploymentUIDs reads, sorted, the UIDs of a kubectl list of Deployments. A list with no
// Deployment, or one without a UID, is an error: the journey compares them to tell a workload
// the cell kept from one it replaced.
func DeploymentUIDs(raw string) ([]string, error) {
	var list struct {
		Items *[]struct {
			Metadata struct {
				Name string `json:"name"`
				UID  string `json:"uid"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, fmt.Errorf("the Deployments are not JSON: %w", err)
	}
	if list.Items == nil {
		return nil, errors.New("the answer is not a list")
	}
	if len(*list.Items) == 0 {
		return nil, errors.New("the list has no Deployment")
	}
	uids := make([]string, 0, len(*list.Items))
	for _, item := range *list.Items {
		if item.Metadata.UID == "" {
			return nil, fmt.Errorf("the Deployment %q has no UID", item.Metadata.Name)
		}
		uids = append(uids, item.Metadata.UID)
	}
	sort.Strings(uids)
	return uids, nil
}

// ReadDeploymentUIDs reads the UIDs of the Deployments in namespace on cell.
func ReadDeploymentUIDs(ctx context.Context, kubectl Kubectl, cell, namespace string) ([]string, error) {
	out, err := kubectl(ctx, "--context", cell, "-n", namespace, "get", "deployments.apps", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("list the Deployments of %s on %s: %w", namespace, cell, err)
	}
	return DeploymentUIDs(out)
}

// NamespaceExists reports whether cell has namespace. A namespace in Terminating is still
// there; only one the cell answers nothing for is gone. A cell that could not be read is an
// error, never a gone namespace.
func NamespaceExists(ctx context.Context, kubectl Kubectl, cell, namespace string) (bool, error) {
	out, err := kubectl(ctx, "--context", cell, "get", "namespace", namespace, "--ignore-not-found", "-o", "json")
	if err != nil {
		return false, fmt.Errorf("read the namespace %s on %s: %w", namespace, cell, err)
	}
	if strings.TrimSpace(out) == "" {
		return false, nil
	}
	var ns struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal([]byte(out), &ns); err != nil || ns.Kind != "Namespace" {
		return false, fmt.Errorf("the cell %s answered something other than the namespace %s: %s", cell, namespace, truncate(out, 200))
	}
	return true, nil
}

// CreateEnvironment creates environment in project. An environment that exists is a refusal:
// the journey creates its environments after the pin, so a cell that delivers through the
// operator registers them.
func (e *Engine) CreateEnvironment(ctx context.Context, project, environment string) error {
	return e.json(ctx, http.MethodPost, "/api/v1/environments", nil, map[string]string{"name": environment, "project": project}, nil)
}

// OpenPreview opens the preview of pull request pullRequest of project, at branch and commit,
// the way the GitHub webhook does: the preview builds the apps of the project's latest build.
func (e *Engine) OpenPreview(ctx context.Context, project string, pullRequest int, branch, commit string) (Preview, error) {
	var preview Preview
	path := "/api/v1/projects/" + url.PathEscape(project) + "/previews"
	body := map[string]any{"pr_number": pullRequest, "branch": branch, "commit_sha": commit}
	if err := e.json(ctx, http.MethodPost, path, idempotencyKey(), body, &preview); err != nil {
		return Preview{}, err
	}
	if preview.ID == "" {
		return Preview{}, fmt.Errorf("POST %s answered no preview id", path)
	}
	return preview, nil
}

// ClosePreview asks for the deletion of preview id of project.
func (e *Engine) ClosePreview(ctx context.Context, project, id string) error {
	return e.json(ctx, http.MethodDelete, "/api/v1/projects/"+url.PathEscape(project)+"/previews/"+url.PathEscape(id), nil, nil, nil)
}

// ReleaseStatus reads the status of a release (ACTIVE, SUPERSEDED, ...) through the API's
// admin inspection at base, authenticated with the operator secret of the admin routes. A
// refusal gives the status and the API's answer, never the secret.
func ReleaseStatus(ctx context.Context, client *http.Client, base, secret, releaseID string) (string, error) {
	path := "/api/v1/admin/releases/" + url.PathEscape(releaseID) + "/inspect"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+path, nil)
	if err != nil {
		return "", fmt.Errorf("build GET %s: %w", path, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Service-Auth", secret)
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("GET %s: read the answer: %w", path, err)
	}
	answer := strings.TrimSpace(string(raw))
	if secret != "" {
		answer = strings.ReplaceAll(answer, secret, "[redacted]")
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET %s answered HTTP %d: %s", path, resp.StatusCode, truncate(answer, 400))
	}
	var inspection struct {
		ReleaseID string `json:"release_id"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal(raw, &inspection); err != nil {
		return "", fmt.Errorf("GET %s: the answer is not JSON: %s", path, truncate(answer, 200))
	}
	if inspection.ReleaseID != releaseID || inspection.Status == "" {
		return "", fmt.Errorf("GET %s answered release %q with status %q", path, inspection.ReleaseID, inspection.Status)
	}
	return inspection.Status, nil
}

// Team reads the team of the engine's token from GET /api/v1/billing, the one read that names
// it before the account has a project. The journey pins the team before it creates anything.
func (e *Engine) Team(ctx context.Context) (string, error) {
	var billing struct {
		Team string `json:"team"`
	}
	if err := e.json(ctx, http.MethodGet, "/api/v1/billing", nil, nil, &billing); err != nil {
		return "", err
	}
	if billing.Team == "" {
		return "", errors.New("GET /api/v1/billing answered no team")
	}
	return billing.Team, nil
}

const (
	// RollbackDomainEnv names the custom domain the promote, preview and domain journey
	// attaches, adds, rolls back under and removes. It is not app-lifecycle's domain: the two
	// journeys run at the same time, and a domain belongs to one team. Unset, the journey fails.
	RollbackDomainEnv = "LOOP_RUNTIME_DOGFOOD_ROLLBACK_DOMAIN"
	// RollbackVerifyRecordEnv names the record of VerifyZoneEnv that the verification name of
	// that domain points to.
	RollbackVerifyRecordEnv = "LOOP_RUNTIME_DOGFOOD_ROLLBACK_VERIFY_RECORD"
)

// DeliveryDomainFromEnv reads the domain the promote, preview and domain journey attaches and
// where its verification record is written. It fails naming every variable that is not set.
func DeliveryDomainFromEnv() (CustomDomainSetup, error) {
	setup := CustomDomainSetup{
		Domain:    os.Getenv(RollbackDomainEnv),
		Zone:      os.Getenv(VerifyZoneEnv),
		Record:    os.Getenv(RollbackVerifyRecordEnv),
		TokenFile: os.Getenv(DNSTokenFileEnv),
	}
	var missing []string
	for _, v := range []struct{ name, value string }{
		{RollbackDomainEnv, setup.Domain}, {VerifyZoneEnv, setup.Zone},
		{RollbackVerifyRecordEnv, setup.Record}, {DNSTokenFileEnv, setup.TokenFile},
	} {
		if v.value == "" {
			missing = append(missing, v.name)
		}
	}
	if len(missing) > 0 {
		return setup, fmt.Errorf("the journey's custom domain is not set up: set %s", strings.Join(missing, ", "))
	}
	return setup, nil
}
