// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package github

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
)

// The deploy descriptor is the single rule that decides whether a repository
// can be deployed from GitHub. Connect refuses what this refuses, and a push
// deploys only what this accepts.
func TestParseDeployDescriptor_AcceptsAMappingThatDeclaresApps(t *testing.T) {
	d, err := ParseDeployDescriptor([]byte(minimalLoopRuntimeYaml))

	if err != nil {
		t.Fatalf("ParseDeployDescriptor: %v", err)
	}
	if d.Project != "my-app" || len(d.Apps) != 1 {
		t.Errorf("descriptor = %+v, want project my-app with 1 app", d)
	}
}

func TestParseDeployDescriptor_RefusesWhatNoDeployCouldBuild(t *testing.T) {
	cases := map[string]string{
		"empty file":              "",
		"whitespace only":         "   \n\t  ",
		"not YAML":                "not: valid: yaml: ::\n  - broken",
		"a list, not a mapping":   "- api\n- web\n",
		"a mapping with no apps":  "name: my-app\nframework: node\n",
		"apps present but empty":  "project: my-app\napps: {}\n",
		"apps that is not a map":  "project: my-app\napps:\n  - api\n",
		"a scalar document":       "just-a-string\n",
		"an explicit null":        "~\n",
		"a mapping with no field": "{}\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			d, err := ParseDeployDescriptor([]byte(content))

			var invalid *InvalidDeployDescriptorError
			if !errors.As(err, &invalid) {
				t.Fatalf("ParseDeployDescriptor = (%+v, %v), want *InvalidDeployDescriptorError", d, err)
			}
			if invalid.Error() == "" {
				t.Error("the refusal must carry a message the user can act on")
			}
		})
	}
}

// A push whose loopzero.yaml declares no app used to submit a build with zero
// apps, while Connect accepted the same file. The push must now deploy
// nothing, exactly as Connect refuses it.
func TestHandlePush_DescriptorWithoutAppsSubmitsNoBuild(t *testing.T) {
	submitter := &fakeBuildSubmitter{}
	d := newTestDeployer(t, "project: my-app\n", AutoDeployConfig{
		ObjectStore: &fakeObjectUploader{}, SourceArchives: newMemorySources(), BuildSubmitter: submitter,
	})

	err := d.HandlePush(context.Background(), PushRequest{
		RepoFullName: "owner/repo", Branch: "main", CommitSHA: "sha1234567", InstallationID: 1,
		TenantID: "tenant-1", ProjectName: "my-app",
	})

	if err != nil {
		t.Fatalf("HandlePush = %v, want nil (not deployable is not a failure)", err)
	}
	if submitter.submittedReq != nil {
		t.Errorf("a build was submitted for a descriptor with no apps: %+v", submitter.submittedReq)
	}
}

func TestHandlePush_EmptyDescriptorSubmitsNoBuild(t *testing.T) {
	submitter := &fakeBuildSubmitter{}
	d := newTestDeployer(t, "\n", AutoDeployConfig{
		ObjectStore: &fakeObjectUploader{}, SourceArchives: newMemorySources(), BuildSubmitter: submitter,
	})

	if err := d.HandlePush(context.Background(), PushRequest{
		RepoFullName: "owner/repo", Branch: "main", CommitSHA: "sha1234567", InstallationID: 1,
		TenantID: "tenant-1", ProjectName: "my-app",
	}); err != nil {
		t.Fatalf("HandlePush = %v, want nil", err)
	}
	if submitter.submittedReq != nil {
		t.Errorf("a build was submitted for an empty descriptor: %+v", submitter.submittedReq)
	}
}

func TestPrepareSourceBundle_DescriptorWithoutAppsIsRefusedAndNothingStaged(t *testing.T) {
	sources := newMemorySources()
	d := newTestDeployer(t, "project: my-app\n", AutoDeployConfig{ObjectStore: &fakeObjectUploader{}, SourceArchives: sources})

	prepared, err := d.PrepareSourceBundle(context.Background(), "owner/repo", "sha4", 1, "tenant-1")

	var invalid *InvalidDeployDescriptorError
	if !errors.As(err, &invalid) || prepared.Descriptor != nil {
		t.Fatalf("PrepareSourceBundle = (%+v, %v), want the descriptor refused", prepared.Descriptor, err)
	}
	if len(sources.records) != 0 {
		t.Error("the archive of a commit whose descriptor is refused was staged")
	}
}

// Every app is built by the canonical Dockerfile, which needs a runtime on the
// fixed stack (node or python) and a start command. A descriptor without them
// was connected, and then every push failed in the build: `framework: node`
// (a field older CLI releases wrote) built as runtime "unsupported", and an app with
// no `start` failed generating its Dockerfile. Both builds reported "missing
// image digest", which names neither field.
func TestParseDeployDescriptor_RefusesAppsTheBuildCannotMake(t *testing.T) {
	cases := map[string]struct{ content, mentions string }{
		"no runtime":          {"apps:\n  web:\n    framework: node\n    start: node server.js\n", "runtime"},
		"unsupported runtime": {"apps:\n  web:\n    runtime: go\n    start: ./server\n", "runtime"},
		"no start command":    {"apps:\n  web:\n    runtime: node\n", "start"},
		"one bad app of two":  {"apps:\n  api:\n    runtime: python\n    start: python app.py\n  web:\n    runtime: node\n", "web"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d, err := ParseDeployDescriptor([]byte(tc.content))

			var invalid *InvalidDeployDescriptorError
			if !errors.As(err, &invalid) {
				t.Fatalf("ParseDeployDescriptor = (%+v, %v), want *InvalidDeployDescriptorError", d, err)
			}
			if !strings.Contains(invalid.Error(), tc.mentions) {
				t.Errorf("refusal %q does not name %q", invalid.Error(), tc.mentions)
			}
		})
	}
}

func TestParseDeployDescriptor_AcceptsNodeAndPythonAppsWithAStartCommand(t *testing.T) {
	content := "apps:\n  web:\n    runtime: node\n    start: node server.js\n  api:\n    runtime: python\n    start: python app.py\n"

	if _, err := ParseDeployDescriptor([]byte(content)); err != nil {
		t.Fatalf("ParseDeployDescriptor: %v", err)
	}
}

// unreadableDescriptorTree serves a source tree from disk but fails every read
// of the descriptor, as a disk or permission error would.
type unreadableDescriptorTree struct{ fs.FS }

var errDescriptorRead = errors.New("input/output error")

func (t unreadableDescriptorTree) Open(name string) (fs.File, error) {
	if slices.Contains(DeployDescriptorPaths, name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: errDescriptorRead}
	}
	return t.FS.Open(name)
}

func (t unreadableDescriptorTree) Lstat(name string) (fs.FileInfo, error) {
	return fs.Lstat(t.FS, name)
}

func (t unreadableDescriptorTree) ReadLink(name string) (string, error) {
	return fs.ReadLink(t.FS, name)
}

// A descriptor that is there and cannot be read is not an absent one. The
// preview used to fall back to the apps of the last build on any error, so a
// read failure built apps the pull request may not declare (#1375).
func TestPrepareSourceBundle_ADescriptorThatCannotBeReadBuildsNoPreview(t *testing.T) {
	sources := newMemorySources()
	d := newTestDeployer(t, minimalLoopRuntimeYaml, AutoDeployConfig{
		ObjectStore: &fakeObjectUploader{}, SourceArchives: sources,
		SourceTree: func(dir string) fs.ReadLinkFS { return unreadableDescriptorTree{os.DirFS(dir)} },
	})

	prepared, err := d.PrepareSourceBundle(context.Background(), "owner/repo", "sha-unreadable", 1, "tenant-1")

	if !errors.Is(err, errDescriptorRead) {
		t.Fatalf("PrepareSourceBundle = (%+v, %v), want the read error", prepared.Descriptor, err)
	}
	if errors.Is(err, ErrNoDeployDescriptor) {
		t.Error("a descriptor that cannot be read was reported as absent")
	}
	if len(sources.records) != 0 {
		t.Error("the archive was staged for a preview whose descriptor could not be read")
	}
}

// A descriptor that is a link is refused, whatever it points at: the archive
// extractor refuses links, and the descriptor is read with fs.Lstat so a link
// that got through is not followed.
func TestDeployDescriptorIn_ALinkedDescriptorIsRefused(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/actual.yaml", []byte(minimalLoopRuntimeYaml), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("actual.yaml", dir+"/"+DeployDescriptorPath); err != nil {
		t.Fatal(err)
	}
	_, err := DeployDescriptorIn(dir)
	var invalid *InvalidDeployDescriptorError
	if !errors.As(err, &invalid) || invalid.Reason != "must be a regular file." {
		t.Fatalf("DeployDescriptorIn(linked descriptor) = %v, want the regular file refusal", err)
	}
}
