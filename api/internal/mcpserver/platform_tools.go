// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mcpserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Each tool maps to one route in protected_routes.go and adds nothing the API does not
// decide: limits, roles and plan checks stay in the API, and its errors reach the model
// as they are (engineResult).

type projectInput struct {
	Project string `json:"project" jsonschema:"project name"`
}

type projectEnvInput struct {
	Project     string `json:"project" jsonschema:"project name"`
	Environment string `json:"environment,omitempty" jsonschema:"environment name; defaults to production"`
}

type pageInput struct {
	Limit  int `json:"limit,omitempty" jsonschema:"maximum number of items to return"`
	Offset int `json:"offset,omitempty" jsonschema:"number of items to skip"`
}

func (p pageInput) query(q url.Values) url.Values {
	if q == nil {
		q = url.Values{}
	}
	if p.Limit > 0 {
		q.Set("limit", strconv.Itoa(p.Limit))
	}
	if p.Offset > 0 {
		q.Set("offset", strconv.Itoa(p.Offset))
	}
	return q
}

func setIf(q url.Values, key, value string) {
	if value != "" {
		q.Set(key, value)
	}
}

// newIdempotencyKey returns a fresh key for routes that require one. A tool call is one
// attempt; the client's own retry of the same call is a new call.
func newIdempotencyKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "mcp-" + hex.EncodeToString(b)
}

// get registers a read-only tool whose route is built from its input.
func get[In any](s *mcp.Server, e *Engine, name, title, description string, route func(In) (string, url.Values, error)) {
	mcp.AddTool(s, &mcp.Tool{Name: name, Title: title, Description: description, Annotations: readOnly},
		func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
			path, q, err := route(in)
			if err != nil {
				return toolError("%v", err), nil, nil
			}
			return call(ctx, e, req, scopeRead, engineRequest{Method: http.MethodGet, Path: path, Query: q})
		})
}

// mutate registers a tool that changes state.
func mutate[In any](s *mcp.Server, e *Engine, name, title, description, scope string, ann *mcp.ToolAnnotations, build func(In) (engineRequest, error)) {
	mcp.AddTool(s, &mcp.Tool{Name: name, Title: title, Description: description, Annotations: ann},
		func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
			er, err := build(in)
			if err != nil {
				return toolError("%v", err), nil, nil
			}
			return call(ctx, e, req, scope, er)
		})
}

func registerPlatformTools(s *mcp.Server, e *Engine) {
	registerProjectTools(s, e)
	registerDeployTools(s, e)
	registerSourceTools(s, e)
	registerOperationTools(s, e)
	registerEnvironmentTools(s, e)
	registerSecretTools(s, e)
	registerDomainTools(s, e)
	registerRepositoryTools(s, e)
	registerPreviewTools(s, e)
	registerAccountTools(s, e)
	registerArtifactTools(s, e)
}

func registerProjectTools(s *mcp.Server, e *Engine) {
	get(s, e, "list_projects", "List projects", "Lists the team's projects with their environments and last deploy.",
		func(in pageInput) (string, url.Values, error) { return "/api/v1/projects", in.query(nil), nil })
	get(s, e, "get_project", "Get project", "Returns one project.",
		func(in projectInput) (string, url.Values, error) {
			p, err := enginePath("projects", in.Project)
			return p, nil, err
		})
	get(s, e, "get_project_status", "Get project status", "Returns the state of one environment of a project: last build, active release, sync status, public URL and replicas.",
		func(in projectEnvInput) (string, url.Values, error) {
			p, err := enginePath("projects", in.Project, "status")
			q := url.Values{}
			setIf(q, "env", in.Environment)
			return p, q, err
		})
	type createProject struct {
		Name string `json:"name" jsonschema:"project name: lowercase letters, digits and hyphens (RFC 1123)"`
	}
	mutate(s, e, "create_project", "Create project", "Creates a project with its production and preview environments.", scopeWrite, additive,
		func(in createProject) (engineRequest, error) {
			return engineRequest{Method: http.MethodPost, Path: "/api/v1/projects", Body: map[string]string{"name": in.Name}}, nil
		})
	mutate(s, e, "delete_project", "Delete project", "Deletes a project with all its environments, releases and domains. Cannot be undone.", scopeDelete, destructive,
		func(in projectInput) (engineRequest, error) {
			p, err := enginePath("projects", in.Project)
			return engineRequest{Method: http.MethodDelete, Path: p}, err
		})
}

func registerDeployTools(s *mcp.Server, e *Engine) {
	type buildInput struct {
		BuildID string `json:"build_id" jsonschema:"build id"`
	}
	type listBuilds struct {
		Project     string `json:"project" jsonschema:"project name"`
		Environment string `json:"environment,omitempty" jsonschema:"only builds of this environment"`
		pageInput
	}
	get(s, e, "list_builds", "List builds", "Lists a project's builds, newest first.",
		func(in listBuilds) (string, url.Values, error) {
			p, err := enginePath("projects", in.Project, "builds")
			q := in.query(nil)
			setIf(q, "env", in.Environment)
			return p, q, err
		})
	get(s, e, "get_build", "Get build", "Returns one build with its status, apps, timings, error and deploy status.",
		func(in buildInput) (string, url.Values, error) {
			p, err := enginePath("builds", in.BuildID)
			return p, nil, err
		})
	type buildLogs struct {
		BuildID string `json:"build_id" jsonschema:"build id"`
		Tail    int    `json:"tail,omitempty" jsonschema:"return only the last N lines"`
		Step    string `json:"step,omitempty" jsonschema:"only lines of this build step"`
	}
	get(s, e, "get_build_logs", "Get build logs", "Returns the log lines of a build.",
		func(in buildLogs) (string, url.Values, error) {
			p, err := enginePath("builds", in.BuildID, "logs")
			q := url.Values{}
			if in.Tail > 0 {
				q.Set("tail", strconv.Itoa(in.Tail))
			}
			setIf(q, "step", in.Step)
			return p, q, err
		})
	mutate(s, e, "cancel_build", "Cancel build", "Cancels a build that has not finished.", scopeWrite, destructive,
		func(in buildInput) (engineRequest, error) {
			p, err := enginePath("builds", in.BuildID, "cancel")
			return engineRequest{Method: http.MethodPost, Path: p}, err
		})
	mutate(s, e, "redeploy", "Redeploy a build", "Builds and deploys again the project, environment, commit and apps of an earlier build. A project connected to GitHub also deploys on every push to its branch.", scopeWrite, additive,
		func(in buildInput) (engineRequest, error) {
			if in.BuildID == "" {
				return engineRequest{}, errEmpty("build_id")
			}
			return engineRequest{Method: http.MethodPost, Path: "/api/v1/builds", Body: map[string]string{"redeploy_of": in.BuildID}, IdempotencyKey: newIdempotencyKey()}, nil
		})
}

func registerOperationTools(s *mcp.Server, e *Engine) {
	type metrics struct {
		Project     string `json:"project" jsonschema:"project name"`
		Signal      string `json:"signal,omitempty" jsonschema:"one of uptime_24h, replicas_ready, p95_latency, error_rate, rps, cpu_usage, memory_usage, cpu_limit, memory_limit, restarts_1h, status_terminal, alerts_active, last_deploy_time; defaults to uptime_24h"`
		Range       string `json:"range,omitempty" jsonschema:"one of 30m, 1h, 24h, 7d; defaults to 7d"`
		Environment string `json:"environment,omitempty" jsonschema:"defaults to production"`
	}
	get(s, e, "get_metrics", "Get metrics", "Returns one metric of a project environment as a time series.",
		func(in metrics) (string, url.Values, error) {
			p, err := enginePath("projects", in.Project, "metrics")
			q := url.Values{}
			setIf(q, "signal", in.Signal)
			setIf(q, "range", in.Range)
			setIf(q, "env", in.Environment)
			return p, q, err
		})
	type scale struct {
		Project     string `json:"project" jsonschema:"project name"`
		Environment string `json:"environment" jsonschema:"environment name"`
		App         string `json:"app" jsonschema:"app name inside the project"`
		Replicas    *int   `json:"replicas,omitempty" jsonschema:"fixed number of replicas; leave empty to set autoscaling"`
		Min         *int   `json:"min,omitempty" jsonschema:"autoscaling minimum"`
		Max         *int   `json:"max,omitempty" jsonschema:"autoscaling maximum"`
		CPU         *int   `json:"cpu,omitempty" jsonschema:"autoscaling CPU target, percent"`
		Memory      *int   `json:"memory,omitempty" jsonschema:"autoscaling memory target, percent"`
	}
	mutate(s, e, "scale", "Scale an app", "Sets a fixed replica count, or autoscaling bounds, for one app. Send replicas or the autoscaling fields, not both.", scopeWrite, idempotent,
		func(in scale) (engineRequest, error) {
			p, err := enginePath("projects", in.Project, "scale")
			body := map[string]any{"environment": in.Environment, "app": in.App}
			for k, v := range map[string]*int{"replicas": in.Replicas, "min": in.Min, "max": in.Max, "cpu": in.CPU, "memory": in.Memory} {
				if v != nil {
					body[k] = *v
				}
			}
			return engineRequest{Method: http.MethodPost, Path: p, Body: body}, err
		})
	type rollback struct {
		Project     string `json:"project" jsonschema:"project name"`
		Environment string `json:"environment" jsonschema:"environment to roll back"`
		ToReleaseID string `json:"to_release_id,omitempty" jsonschema:"release to restore; defaults to the previous one"`
		BuildID     string `json:"build_id,omitempty" jsonschema:"restore the release of this build"`
	}
	mutate(s, e, "rollback", "Roll back", "Replaces the live release of an environment with an earlier one.", scopeWrite, destructive,
		func(in rollback) (engineRequest, error) {
			p, err := enginePath("projects", in.Project, "rollback")
			body := map[string]string{"environment": in.Environment}
			if in.ToReleaseID != "" {
				body["to_release_id"] = in.ToReleaseID
			}
			if in.BuildID != "" {
				body["build_id"] = in.BuildID
			}
			return engineRequest{Method: http.MethodPost, Path: p, Body: body}, err
		})
	type listRollbacks struct {
		Project string `json:"project" jsonschema:"project name"`
		Limit   int    `json:"limit,omitempty" jsonschema:"maximum number of rollbacks"`
	}
	get(s, e, "list_rollbacks", "List rollbacks", "Lists a project's rollbacks, newest first.",
		func(in listRollbacks) (string, url.Values, error) {
			p, err := enginePath("projects", in.Project, "rollbacks")
			return p, pageInput{Limit: in.Limit}.query(nil), err
		})
	type promote struct {
		Project string `json:"project" jsonschema:"project name"`
		From    string `json:"from" jsonschema:"environment whose live release is copied"`
		To      string `json:"to" jsonschema:"environment that receives it"`
	}
	mutate(s, e, "promote", "Promote a release", "Deploys the live release of one environment to another, replacing what runs there.", scopeWrite, destructive,
		func(in promote) (engineRequest, error) {
			p, err := enginePath("projects", in.Project, "promote")
			return engineRequest{Method: http.MethodPost, Path: p, Body: map[string]string{"from": in.From, "to": in.To}}, err
		})
}

func registerEnvironmentTools(s *mcp.Server, e *Engine) {
	type listEnvs struct {
		Project string `json:"project,omitempty" jsonschema:"only environments of this project"`
		pageInput
	}
	get(s, e, "list_environments", "List environments", "Lists environments with their replicas and health.",
		func(in listEnvs) (string, url.Values, error) {
			q := in.query(nil)
			setIf(q, "project", in.Project)
			return "/api/v1/environments", q, nil
		})
	type envRef struct {
		Name    string `json:"name" jsonschema:"environment name"`
		Project string `json:"project,omitempty" jsonschema:"project name; needed when several projects have the environment"`
	}
	get(s, e, "get_environment", "Get environment", "Returns one environment.",
		func(in envRef) (string, url.Values, error) {
			p, err := enginePath("environments", in.Name)
			q := url.Values{}
			setIf(q, "project", in.Project)
			return p, q, err
		})
	type createEnv struct {
		Name    string `json:"name" jsonschema:"environment name"`
		Project string `json:"project" jsonschema:"project name"`
	}
	mutate(s, e, "create_environment", "Create environment", "Creates an environment in a project.", scopeWrite, additive,
		func(in createEnv) (engineRequest, error) {
			return engineRequest{Method: http.MethodPost, Path: "/api/v1/environments", Body: map[string]string{"name": in.Name, "project": in.Project}}, nil
		})
	mutate(s, e, "delete_environment", "Delete environment", "Deletes an environment with its releases. Production cannot be deleted.", scopeDelete, destructive,
		func(in envRef) (engineRequest, error) {
			p, err := enginePath("environments", in.Name)
			q := url.Values{}
			setIf(q, "project", in.Project)
			return engineRequest{Method: http.MethodDelete, Path: p, Query: q}, err
		})
}

func registerSecretTools(s *mcp.Server, e *Engine) {
	type listSecrets struct {
		Project     string `json:"project" jsonschema:"project name"`
		Environment string `json:"environment,omitempty" jsonschema:"only secrets of this environment"`
	}
	get(s, e, "list_secrets", "List secrets", "Lists secret names per environment and app. Values are never returned.",
		func(in listSecrets) (string, url.Values, error) {
			q := url.Values{}
			setIf(q, "project", in.Project)
			setIf(q, "env", in.Environment)
			return "/api/v1/secrets", q, nil
		})
	type setSecret struct {
		Project     string `json:"project" jsonschema:"project name"`
		Environment string `json:"environment" jsonschema:"environment name"`
		App         string `json:"app" jsonschema:"app name"`
		Name        string `json:"name" jsonschema:"secret name: uppercase letters, digits and underscores, starting with a letter"`
		Value       string `json:"value" jsonschema:"secret value, at most 64 KiB"`
	}
	mutate(s, e, "set_secret", "Set secret", "Creates or replaces a secret of one app. The value is stored encrypted and never shown again.", scopeWrite, idempotent,
		func(in setSecret) (engineRequest, error) {
			return engineRequest{Method: http.MethodPost, Path: "/api/v1/secrets", Query: url.Values{"project": {in.Project}},
				Body: map[string]string{"name": in.Name, "value": in.Value, "environment": in.Environment, "app": in.App}}, nil
		})
	type bulkSecret struct {
		Name  string   `json:"name" jsonschema:"secret name"`
		Value string   `json:"value" jsonschema:"secret value"`
		Envs  []string `json:"envs" jsonschema:"environments that receive the secret"`
	}
	type setSecretsBulk struct {
		Project string       `json:"project" jsonschema:"project name"`
		Secrets []bulkSecret `json:"secrets" jsonschema:"up to 100 secrets"`
	}
	mutate(s, e, "set_secrets_bulk", "Set several secrets", "Creates or replaces up to 100 secrets across environments in one call.", scopeWrite, idempotent,
		func(in setSecretsBulk) (engineRequest, error) {
			return engineRequest{Method: http.MethodPost, Path: "/api/v1/secrets/bulk", Body: map[string]any{"project": in.Project, "secrets": in.Secrets}}, nil
		})
	type deleteSecret struct {
		Project     string `json:"project" jsonschema:"project name"`
		Environment string `json:"environment" jsonschema:"environment name"`
		App         string `json:"app,omitempty" jsonschema:"app name"`
		Name        string `json:"name" jsonschema:"secret name"`
	}
	mutate(s, e, "delete_secret", "Delete secret", "Deletes a secret. The app loses it on its next release.", scopeDelete, destructive,
		func(in deleteSecret) (engineRequest, error) {
			p, err := enginePath("secrets", in.Name)
			q := url.Values{}
			setIf(q, "project", in.Project)
			setIf(q, "environment", in.Environment)
			setIf(q, "app", in.App)
			return engineRequest{Method: http.MethodDelete, Path: p, Query: q}, err
		})
}

func registerDomainTools(s *mcp.Server, e *Engine) {
	type listDomains struct {
		Project     string `json:"project,omitempty" jsonschema:"only domains of this project"`
		Environment string `json:"environment,omitempty" jsonschema:"only domains of this environment"`
		pageInput
	}
	get(s, e, "list_domains", "List domains", "Lists custom domains with their verification and TLS status.",
		func(in listDomains) (string, url.Values, error) {
			q := in.query(nil)
			setIf(q, "project", in.Project)
			setIf(q, "environment", in.Environment)
			return "/api/v1/domains", q, nil
		})
	type domainRef struct {
		Domain string `json:"domain" jsonschema:"domain name, such as app.example.com"`
	}
	get(s, e, "get_domain", "Get domain", "Returns one domain with the DNS records the user must create.",
		func(in domainRef) (string, url.Values, error) {
			p, err := enginePath("domains", in.Domain)
			return p, nil, err
		})
	get(s, e, "get_domain_dns_records", "Get domain DNS records", "Returns the DNS records of a domain whose zone LoopScale manages.",
		func(in domainRef) (string, url.Values, error) {
			p, err := enginePath("domains", in.Domain, "dns-records")
			return p, nil, err
		})
	type addDomain struct {
		Domain      string `json:"domain" jsonschema:"domain name"`
		Project     string `json:"project" jsonschema:"project name"`
		App         string `json:"app" jsonschema:"app that serves the domain"`
		Environment string `json:"environment" jsonschema:"environment that serves the domain"`
	}
	mutate(s, e, "add_domain", "Add domain", "Attaches a custom domain to an app and returns the DNS records that prove ownership.", scopeWrite, additive,
		func(in addDomain) (engineRequest, error) {
			return engineRequest{Method: http.MethodPost, Path: "/api/v1/domains", IdempotencyKey: newIdempotencyKey(),
				Body: map[string]string{"domain": in.Domain, "project": in.Project, "app": in.App, "environment": in.Environment}}, nil
		})
	mutate(s, e, "verify_domain", "Verify domain", "Checks the DNS records of a domain and, once they match, starts serving it.", scopeWrite, idempotent,
		func(in domainRef) (engineRequest, error) {
			p, err := enginePath("domains", in.Domain, "verify")
			return engineRequest{Method: http.MethodPost, Path: p}, err
		})
	mutate(s, e, "remove_domain", "Remove domain", "Stops serving a custom domain and removes it.", scopeDelete, destructive,
		func(in domainRef) (engineRequest, error) {
			p, err := enginePath("domains", in.Domain)
			return engineRequest{Method: http.MethodDelete, Path: p}, err
		})
}

func registerRepositoryTools(s *mcp.Server, e *Engine) {
	get(s, e, "list_github_installations", "List GitHub installations", "Lists the GitHub App installations linked to the team.",
		func(noInput) (string, url.Values, error) {
			return "/api/v1/integrations/github/installations", nil, nil
		})
	type installation struct {
		InstallationID string `json:"installation_id" jsonschema:"GitHub App installation id"`
	}
	get(s, e, "list_github_repositories", "List GitHub repositories", "Lists the repositories one GitHub App installation can reach.",
		func(in installation) (string, url.Values, error) {
			p, err := enginePath("integrations", "github", "installations", in.InstallationID, "repositories")
			return p, nil, err
		})
	get(s, e, "get_repository_connection", "Get repository connection", "Returns the GitHub repository connected to a project, if any.",
		func(in projectInput) (string, url.Values, error) {
			p, err := enginePath("projects", in.Project, "connect")
			return p, nil, err
		})
	type connect struct {
		Project        string `json:"project" jsonschema:"project name"`
		Repo           string `json:"repo" jsonschema:"repository as owner/name"`
		InstallationID int64  `json:"installation_id" jsonschema:"GitHub App installation id"`
		Branch         string `json:"branch,omitempty" jsonschema:"branch that deploys; defaults to main"`
		AutoDeploy     *bool  `json:"auto_deploy,omitempty" jsonschema:"deploy on every push; defaults to true"`
	}
	mutate(s, e, "connect_repository", "Connect repository", "Connects a GitHub repository to a project so pushes to its branch deploy.", scopeWrite, idempotent,
		func(in connect) (engineRequest, error) {
			p, err := enginePath("projects", in.Project, "connect")
			body := map[string]any{"repo": in.Repo, "installation_id": in.InstallationID}
			if in.Branch != "" {
				body["branch"] = in.Branch
			}
			if in.AutoDeploy != nil {
				body["auto_deploy"] = *in.AutoDeploy
			}
			return engineRequest{Method: http.MethodPost, Path: p, Body: body}, err
		})
	mutate(s, e, "disconnect_repository", "Disconnect repository", "Disconnects the GitHub repository of a project; pushes stop deploying.", scopeDelete, destructive,
		func(in projectInput) (engineRequest, error) {
			p, err := enginePath("projects", in.Project, "connect")
			return engineRequest{Method: http.MethodDelete, Path: p}, err
		})
}

func registerPreviewTools(s *mcp.Server, e *Engine) {
	get(s, e, "list_previews", "List previews", "Lists the pull request previews of a project.",
		func(in projectInput) (string, url.Values, error) {
			p, err := enginePath("projects", in.Project, "previews")
			return p, nil, err
		})
	type previewRef struct {
		Project string `json:"project" jsonschema:"project name"`
		ID      string `json:"id" jsonschema:"preview id"`
	}
	mutate(s, e, "delete_preview", "Delete preview", "Deletes a pull request preview environment.", scopeDelete, destructive,
		func(in previewRef) (engineRequest, error) {
			p, err := enginePath("projects", in.Project, "previews", in.ID)
			return engineRequest{Method: http.MethodDelete, Path: p}, err
		})
}

func registerAccountTools(s *mcp.Server, e *Engine) {
	get(s, e, "list_team_members", "List team members", "Lists the members of the team and their roles.",
		func(noInput) (string, url.Values, error) { return "/api/v1/teams/members", nil, nil })
	type audit struct {
		Action       string `json:"action,omitempty" jsonschema:"only entries with this action"`
		ResourceType string `json:"resource_type,omitempty" jsonschema:"only entries about this kind of resource"`
		Since        string `json:"since,omitempty" jsonschema:"RFC 3339 time or YYYY-MM-DD date"`
		pageInput
	}
	get(s, e, "list_audit_events", "List audit events", "Lists the team's audit log, newest first. Needs the admin role.",
		func(in audit) (string, url.Values, error) {
			q := in.query(nil)
			setIf(q, "action", in.Action)
			setIf(q, "resource_type", in.ResourceType)
			setIf(q, "since", in.Since)
			return "/api/v1/audit", q, nil
		})
}

func registerArtifactTools(s *mcp.Server, e *Engine) {
	get(s, e, "list_artifacts", "List artifacts", "Lists the artifacts (published pages) the user owns.",
		func(noInput) (string, url.Values, error) { return "/api/v1/artifacts", nil, nil })
	type artifactRef struct {
		ID string `json:"id" jsonschema:"artifact id"`
	}
	get(s, e, "get_artifact", "Get artifact", "Returns one artifact with its URL, visibility and version.",
		func(in artifactRef) (string, url.Values, error) {
			p, err := enginePath("artifacts", in.ID)
			return p, nil, err
		})
	type publishArtifact struct {
		ArtifactID string       `json:"artifact_id,omitempty" jsonschema:"publish a new version of this artifact; omit to create a new artifact"`
		Title      string       `json:"title,omitempty" jsonschema:"title of a new artifact"`
		Files      []sourceFile `json:"files" jsonschema:"the files of the page; index.html is the entry point"`
	}
	mutate(s, e, "publish_artifact", "Publish artifact", "Publishes a static page (HTML with its assets) at a private link, or a new version of an existing artifact when artifact_id is given. Up to 500 files and 2 MiB per call.", scopeWrite, additive,
		func(in publishArtifact) (engineRequest, error) {
			route := "/api/v1/artifacts"
			if in.ArtifactID != "" {
				var err error
				if route, err = enginePath("artifacts", in.ArtifactID, "versions"); err != nil {
					return engineRequest{}, err
				}
			}
			files, err := decodeFiles(in.Files, "per artifact", "publish fewer or smaller files")
			if err != nil {
				return engineRequest{}, err
			}
			body, contentType, err := multipartArtifact(in.Title, files)
			if err != nil {
				return engineRequest{}, err
			}
			return engineRequest{Method: http.MethodPost, Path: route, RawBody: body, ContentType: contentType}, nil
		})
	mutate(s, e, "delete_artifact", "Delete artifact", "Deletes an artifact; its link stops working.", scopeDelete, destructive,
		func(in artifactRef) (engineRequest, error) {
			p, err := enginePath("artifacts", in.ID)
			return engineRequest{Method: http.MethodDelete, Path: p}, err
		})
}

// multipartArtifact builds the body the artifacts API reads: a "title" part when given and
// one "file" part per file, whose filename is the path inside the artifact.
func multipartArtifact(title string, files []decodedFile) (*bytes.Buffer, string, error) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	if title != "" {
		if err := w.WriteField("title", title); err != nil {
			return nil, "", err
		}
	}
	for _, f := range files {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "file", "filename": f.path}))
		h.Set("Content-Type", "application/octet-stream")
		part, err := w.CreatePart(h)
		if err != nil {
			return nil, "", err
		}
		if _, err := part.Write(f.content); err != nil {
			return nil, "", err
		}
	}
	if err := w.Close(); err != nil {
		return nil, "", err
	}
	return &body, w.FormDataContentType(), nil
}
