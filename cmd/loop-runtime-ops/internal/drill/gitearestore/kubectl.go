// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package gitearestore

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	scratchNamespace = "gitea-restore-drill"
	scratchPod       = "gitea-restore-drill"
	dumpPod          = "gitea-restore-drill-dump"
	repositoriesRoot = "/data/git/gitea-repositories"

	// scratchConfig is the whole configuration of the scratch Gitea. The app.ini on the
	// restored volume names the running database, so nothing reads it.
	scratchConfig = `[database]
DB_TYPE = postgres
HOST = 127.0.0.1:5432
NAME = gitea
USER = postgres
SSL_MODE = disable
[repository]
ROOT = ` + repositoriesRoot + `
[security]
INSTALL_LOCK = true
`
)

// Kubectl is the Platform over kubectl: the running Gitea and its database in Namespace, and
// Velero in VeleroNamespace.
type Kubectl struct {
	Context   string
	Namespace string
	// Deployment is Gitea's, and Claim the volume claim of its repositories.
	Deployment, Claim string
	// AdminSecret holds the username and password the marker repository is made with.
	AdminSecret     string
	VeleroNamespace string
	// Schedule is the Velero schedule whose backup the drill takes.
	Schedule string
	// PostgresImage runs pg_dump and the scratch database.
	PostgresImage string
	// SnapshotFiles is the directory the emulator writes snapshots to. Empty on AWS.
	SnapshotFiles string
}

func (k Kubectl) raw(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	if k.Context != "" {
		args = append([]string{"--context", k.Context}, args...)
	}
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), fmt.Errorf("kubectl: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func (k Kubectl) kubectl(ctx context.Context, stdin []byte, args ...string) (string, error) {
	out, err := k.raw(ctx, stdin, args...)
	return strings.TrimSpace(string(out)), err
}

// Owner is the administrator's username.
func (k Kubectl) Owner(ctx context.Context) (string, error) {
	owner, _, err := k.admin(ctx)
	return owner, err
}

func (k Kubectl) admin(ctx context.Context) (username, password string, err error) {
	out, err := k.raw(ctx, nil, "-n", k.Namespace, "get", "secret", k.AdminSecret, "-o", "json")
	if err != nil {
		return "", "", err
	}
	var secret struct {
		Data map[string][]byte `json:"data"`
	}
	if err := json.Unmarshal(out, &secret); err != nil {
		return "", "", fmt.Errorf("decode secret %s: %w", k.AdminSecret, err)
	}
	username, password = string(secret.Data["username"]), string(secret.Data["password"])
	if username == "" || password == "" {
		return "", "", fmt.Errorf("secret %s has no username and password", k.AdminSecret)
	}
	return username, password, nil
}

// api calls the running Gitea from inside its pod and returns the HTTP status. The
// credential reaches curl on stdin, never on a command line.
func (k Kubectl) api(ctx context.Context, method, path string, body any) (string, error) {
	username, password, err := k.admin(ctx)
	if err != nil {
		return "", err
	}
	config := fmt.Sprintf("user = %s\n", quote(username+":"+password))
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return "", err
		}
		config += fmt.Sprintf("header = \"Content-Type: application/json\"\ndata = %s\n", quote(string(raw)))
	}
	return k.kubectl(ctx, []byte(config), "-n", k.Namespace, "exec", "-i", "deploy/"+k.Deployment, "-c", "gitea", "--",
		"curl", "-sS", "--max-time", "30", "-o", "/dev/null", "-w", "%{http_code}", "-X", method, "-K", "-", "http://127.0.0.1:3000/api/v1"+path)
}

// quote writes a value of a curl config file.
func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// CreateMarker makes the repository and commits the file marker to it.
func (k Kubectl) CreateMarker(ctx context.Context, repo, content string) error {
	_, name, _ := strings.Cut(repo, "/")
	status, err := k.api(ctx, "POST", "/user/repos", map[string]any{"name": name, "private": true, "auto_init": true, "default_branch": "main"})
	if err != nil {
		return err
	}
	if status != "201" {
		return fmt.Errorf("creating %s answered %s", repo, status)
	}
	status, err = k.api(ctx, "POST", "/repos/"+repo+"/contents/marker", map[string]any{
		"message": "restore drill marker", "content": base64.StdEncoding.EncodeToString([]byte(content)),
	})
	if err != nil {
		return err
	}
	if status != "201" {
		return fmt.Errorf("writing the marker to %s answered %s", repo, status)
	}
	return nil
}

// DeleteMarker deletes the repository.
func (k Kubectl) DeleteMarker(ctx context.Context, repo string) error {
	status, err := k.api(ctx, "DELETE", "/repos/"+repo, nil)
	if err != nil {
		return err
	}
	if status != "204" && status != "404" {
		return fmt.Errorf("deleting %s answered %s", repo, status)
	}
	return nil
}

// Findings runs the doctor checks that compare the repositories with the database. Without
// --fix they only read.
func (k Kubectl) Findings(ctx context.Context, where Instance) ([]string, error) {
	doctor := []string{"gitea", "doctor", "check", "--log-file", "", "--run", "check-db-version", "--run", "check-db-consistency", "--run", "synchronize-repo-heads"}
	args := []string{"-n", k.Namespace, "exec", "deploy/" + k.Deployment, "-c", "gitea", "--"}
	if where == Scratch {
		args = []string{"-n", scratchNamespace, "exec", scratchPod, "-c", "gitea", "--"}
		doctor = append(doctor, "--config", "/tmp/app.ini")
	}
	out, err := k.kubectl(ctx, nil, append(args, doctor...)...)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, out)
	}
	return parseDoctor(out)
}

// repositoryTotal is the total in "broken for 1/16 repos". A repository made during the
// drill changes it, and it is no finding.
var repositoryTotal = regexp.MustCompile(`/\d+ repos`)

// parseDoctor returns the warnings and errors of `gitea doctor check`, which exits 0
// whatever it finds, and an error when it stopped before its last check.
func parseDoctor(out string) ([]string, error) {
	if !strings.Contains(out, "All done (checks:") {
		return nil, fmt.Errorf("gitea doctor did not finish: %s", strings.TrimSpace(out))
	}
	var found []string
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		finding := strings.TrimPrefix(line, "- ")
		if line == "ERROR" || strings.HasPrefix(finding, "[W]") || strings.HasPrefix(finding, "[E]") || strings.HasPrefix(finding, "[C]") {
			found = append(found, repositoryTotal.ReplaceAllString(finding, " repos"))
		}
	}
	return found, nil
}

// backupManifest is a Backup with the template of a schedule, kept for an hour.
func backupManifest(schedule []byte, name, namespace string) ([]byte, error) {
	var s struct {
		Spec struct {
			Template map[string]any `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(schedule, &s); err != nil {
		return nil, fmt.Errorf("decode the schedule: %w", err)
	}
	if s.Spec.Template["snapshotVolumes"] != true {
		return nil, errors.New("the schedule takes no volume snapshot, so its backups hold no repository")
	}
	s.Spec.Template["ttl"] = time.Hour.String()
	return json.Marshal(map[string]any{
		"apiVersion": "velero.io/v1", "kind": "Backup",
		"metadata": map[string]any{"name": name, "namespace": namespace}, "spec": s.Spec.Template,
	})
}

// Backup takes the schedule's backup and waits for it.
func (k Kubectl) Backup(ctx context.Context, name string, timeout time.Duration) error {
	schedule, err := k.raw(ctx, nil, "-n", k.VeleroNamespace, "get", "schedules.velero.io", k.Schedule, "-o", "json")
	if err != nil {
		return err
	}
	manifest, err := backupManifest(schedule, name, k.VeleroNamespace)
	if err != nil {
		return err
	}
	if _, err := k.raw(ctx, manifest, "apply", "-f", "-"); err != nil {
		return err
	}
	if err := k.waitVelero(ctx, "backups.velero.io", name, timeout); err != nil {
		return err
	}
	taken, err := k.kubectl(ctx, nil, "-n", k.VeleroNamespace, "get", "backups.velero.io", name, "-o", "jsonpath={.status.csiVolumeSnapshotsCompleted}")
	if err != nil {
		return err
	}
	if taken != "1" {
		return fmt.Errorf("the backup took %q volume snapshots, want 1: does the claim %s carry the label it selects?", taken, k.Claim)
	}
	return nil
}

// waitVelero waits until a backup or a restore has completed, with no failed item.
func (k Kubectl) waitVelero(ctx context.Context, resource, name string, timeout time.Duration) error {
	return poll(ctx, timeout, func() (bool, error) {
		out, err := k.raw(ctx, nil, "-n", k.VeleroNamespace, "get", resource, name, "-o", "json")
		if err != nil {
			return false, err
		}
		var object struct {
			Status struct {
				Phase            string   `json:"phase"`
				FailureReason    string   `json:"failureReason"`
				ValidationErrors []string `json:"validationErrors"`
			} `json:"status"`
		}
		if err := json.Unmarshal(out, &object); err != nil {
			return false, fmt.Errorf("decode %s %s: %w", resource, name, err)
		}
		switch phase := object.Status.Phase; {
		case phase == "Completed":
			return true, nil
		case strings.Contains(phase, "Failed"):
			return false, fmt.Errorf("%s %s is %s: %s %s", resource, name, phase, object.Status.FailureReason, strings.Join(object.Status.ValidationErrors, "; "))
		}
		return false, nil
	})
}

// WaitSnapshotData waits for the file of a snapshot taken after since.
func (k Kubectl) WaitSnapshotData(ctx context.Context, since time.Time, timeout time.Duration) error {
	if k.SnapshotFiles == "" {
		return nil
	}
	return poll(ctx, timeout, func() (bool, error) {
		files, err := filepath.Glob(filepath.Join(k.SnapshotFiles, "*.img"))
		if err != nil {
			return false, err
		}
		for _, file := range files {
			info, err := os.Stat(file)
			if err == nil && info.ModTime().After(since) {
				return true, nil
			}
		}
		return false, nil
	})
}

// DumpDatabase runs pg_dump next to the running Gitea, with the host and the credential
// Gitea itself uses.
func (k Kubectl) DumpDatabase(ctx context.Context, timeout time.Duration) ([]byte, error) {
	database, err := k.kubectl(ctx, nil, "-n", k.Namespace, "exec", "deploy/"+k.Deployment, "-c", "gitea", "--",
		"sed", "-n", `/^\[database\]/,/^\[/{/^\(HOST\|NAME\|SSL_MODE\) *=/p}`, "/data/gitea/conf/app.ini")
	if err != nil {
		return nil, err
	}
	raw, err := k.raw(ctx, nil, "-n", k.Namespace, "get", "deployment", k.Deployment, "-o", "json")
	if err != nil {
		return nil, err
	}
	manifest, err := dumpManifest(database, raw, k.PostgresImage)
	if err != nil {
		return nil, err
	}
	if _, err := k.raw(ctx, manifest, "-n", k.Namespace, "apply", "-f", "-"); err != nil {
		return nil, err
	}
	if _, err := k.raw(ctx, nil, "-n", k.Namespace, "wait", "--for=condition=Ready", "pod/"+dumpPod, "--timeout="+timeout.String()); err != nil {
		return nil, err
	}
	versions, err := k.kubectl(ctx, nil, "-n", k.Namespace, "exec", dumpPod, "--", "sh", "-c",
		`pg_dump --version && psql -XAt -c 'SHOW server_version_num'`)
	if err != nil {
		return nil, err
	}
	client, server, _ := strings.Cut(versions, "\n")
	if err := checkDumpable(client, strings.TrimSpace(server)); err != nil {
		return nil, err
	}
	dump, err := k.raw(ctx, nil, "-n", k.Namespace, "exec", dumpPod, "--", "pg_dump", "-Fc", "--no-owner", "--no-acl")
	if err != nil {
		return nil, err
	}
	if len(dump) == 0 {
		return nil, errors.New("pg_dump wrote nothing")
	}
	return dump, nil
}

var pgDumpVersion = regexp.MustCompile(`^pg_dump \(PostgreSQL\) (\d+)\.(\d+)`)

// checkDumpable refuses a pg_dump older than the server it would dump. pg_dump supports older
// servers only: one behind the server's minor writes what that minor added, such as the
// pg_attver column option of PostgreSQL 16.16, and the restore refuses it. client is the
// output of pg_dump --version, server the server's server_version_num.
func checkDumpable(client, server string) error {
	m := pgDumpVersion.FindStringSubmatch(client)
	if m == nil {
		return fmt.Errorf("read the version of pg_dump from %q", client)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	serverNum, err := strconv.Atoi(server)
	if err != nil {
		return fmt.Errorf("read the server's version from %q: %w", server, err)
	}
	if major*10000+minor < serverNum {
		return fmt.Errorf("pg_dump %d.%d is older than the database server, PostgreSQL %d.%d: run the drill with a --postgres-image of %d.%d or newer",
			major, minor, serverNum/10000, serverNum%10000, serverNum/10000, serverNum%10000)
	}
	return nil
}

// dumpManifest is a pod that can run pg_dump as the running Gitea: libpq reads the host,
// name and TLS mode of its app.ini, and the user and password from the Secret its
// Deployment reads them from.
func dumpManifest(database string, deployment []byte, image string) ([]byte, error) {
	settings := map[string]string{}
	for line := range strings.Lines(database) {
		key, value, _ := strings.Cut(line, "=")
		settings[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	host, port, found := strings.Cut(settings["HOST"], ":")
	if !found {
		port = "5432"
	}
	if host == "" || settings["NAME"] == "" {
		return nil, errors.New("the running Gitea's app.ini names no database")
	}
	type envVar struct {
		Name      string          `json:"name"`
		Value     string          `json:"value,omitempty"`
		ValueFrom json.RawMessage `json:"valueFrom,omitempty"`
	}
	type container struct {
		Env []envVar `json:"env"`
	}
	var d struct {
		Spec struct {
			Template struct {
				Spec struct {
					InitContainers []container `json:"initContainers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(deployment, &d); err != nil {
		return nil, fmt.Errorf("decode the Deployment: %w", err)
	}
	env := []envVar{{Name: "PGHOST", Value: host}, {Name: "PGPORT", Value: port}, {Name: "PGDATABASE", Value: settings["NAME"]}}
	if mode := settings["SSL_MODE"]; mode != "" {
		env = append(env, envVar{Name: "PGSSLMODE", Value: mode})
	}
	names := map[string]string{"GITEA__database__USER": "PGUSER", "GITEA__database__PASSWD": "PGPASSWORD"}
	for _, c := range d.Spec.Template.Spec.InitContainers {
		for _, e := range c.Env {
			if name, ok := names[e.Name]; ok {
				env = append(env, envVar{Name: name, Value: e.Value, ValueFrom: e.ValueFrom})
				delete(names, e.Name)
			}
		}
	}
	if len(names) > 0 {
		return nil, errors.New("the Deployment does not say where Gitea's database user and password come from")
	}
	return json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": dumpPod},
		"spec": map[string]any{
			"restartPolicy": "Never", "automountServiceAccountToken": false,
			"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 70, "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
			"containers": []any{map[string]any{
				"name": "postgres", "image": image, "imagePullPolicy": "Always", "command": []string{"sleep", "3600"}, "env": env,
				"securityContext": restricted(),
			}},
		},
	})
}

func restricted() map[string]any {
	return map[string]any{"allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []string{"ALL"}}}
}

// RestoreVolume restores the claim, and only it, into the scratch namespace.
func (k Kubectl) RestoreVolume(ctx context.Context, backup string, timeout time.Duration) error {
	manifest, err := json.Marshal(map[string]any{
		"apiVersion": "velero.io/v1", "kind": "Restore",
		"metadata": map[string]any{"name": backup, "namespace": k.VeleroNamespace},
		"spec": map[string]any{
			"backupName": backup, "restorePVs": true,
			"namespaceMapping":  map[string]string{k.Namespace: scratchNamespace},
			"includedResources": []string{"persistentvolumeclaims", "volumesnapshots.snapshot.storage.k8s.io"},
		},
	})
	if err != nil {
		return err
	}
	if _, err := k.raw(ctx, manifest, "apply", "-f", "-"); err != nil {
		return err
	}
	return k.waitVelero(ctx, "restores.velero.io", backup, timeout)
}

// StartScratch starts the pod that mounts the restored claim.
func (k Kubectl) StartScratch(ctx context.Context, timeout time.Duration) error {
	image, err := k.kubectl(ctx, nil, "-n", k.Namespace, "get", "deployment", k.Deployment, "-o",
		`jsonpath={.spec.template.spec.containers[?(@.name=="gitea")].image}`)
	if err != nil {
		return err
	}
	if _, err := k.raw(ctx, scratchManifest(image, k.PostgresImage, k.Claim), "-n", scratchNamespace, "apply", "-f", "-"); err != nil {
		return err
	}
	if _, err := k.raw(ctx, nil, "-n", scratchNamespace, "wait", "--for=condition=Ready", "pod/"+scratchPod, "--timeout="+timeout.String()); err != nil {
		events, _ := k.kubectl(ctx, nil, "-n", scratchNamespace, "get", "events", "--sort-by=.lastTimestamp", "-o",
			`jsonpath={range .items[*]}{.reason}: {.message}{"\n"}{end}`)
		return fmt.Errorf("%w; events:\n%s", err, events)
	}
	return nil
}

// scratchManifest is the scratch Gitea, which never serves, and its database. The database
// trusts every connection: only the containers of the pod reach it.
func scratchManifest(gitea, postgres, claim string) []byte {
	objects := []any{
		map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": scratchPod},
			"data": map[string]string{"app.ini": scratchConfig},
		},
		map[string]any{
			"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": scratchPod},
			"spec": map[string]any{
				"restartPolicy": "Never", "automountServiceAccountToken": false,
				"securityContext": map[string]any{"runAsNonRoot": true, "fsGroup": 1000, "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
				"containers": []any{
					map[string]any{
						"name": "gitea", "image": gitea,
						// Gitea writes the secrets it generates back to its configuration.
						"command": []string{"sh", "-c", "cp /etc/gitea-drill/app.ini /tmp/app.ini && exec sleep 3600"},
						"securityContext": map[string]any{
							"runAsUser": 1000, "allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []string{"ALL"}},
						},
						"env": []any{
							map[string]string{"name": "GITEA_WORK_DIR", "value": "/data"}, map[string]string{"name": "HOME", "value": "/tmp"},
						},
						"volumeMounts": []any{
							map[string]any{"name": "data", "mountPath": "/data"}, map[string]any{"name": "config", "mountPath": "/etc/gitea-drill"},
							map[string]any{"name": "tmp", "mountPath": "/tmp"},
						},
					},
					map[string]any{
						"name": "postgres", "image": postgres, "imagePullPolicy": "Always", "args": []string{"-c", "listen_addresses=127.0.0.1"},
						"securityContext": map[string]any{
							"runAsUser": 70, "allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []string{"ALL"}},
						},
						"env": []any{
							map[string]string{"name": "POSTGRES_HOST_AUTH_METHOD", "value": "trust"}, map[string]string{"name": "POSTGRES_DB", "value": "gitea"},
							map[string]string{"name": "PGDATA", "value": "/database/data"},
						},
						// The image's entrypoint runs a server without TCP while it creates the database.
						"readinessProbe": map[string]any{"exec": map[string]any{"command": []string{"pg_isready", "-h", "127.0.0.1", "-d", "gitea"}}, "periodSeconds": 2},
						"volumeMounts":   []any{map[string]any{"name": "database", "mountPath": "/database"}},
					},
				},
				"volumes": []any{
					map[string]any{"name": "data", "persistentVolumeClaim": map[string]any{"claimName": claim}},
					map[string]any{"name": "config", "configMap": map[string]any{"name": scratchPod}},
					map[string]any{"name": "tmp", "emptyDir": map[string]any{}}, map[string]any{"name": "database", "emptyDir": map[string]any{}},
				},
			},
		},
	}
	raw, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": objects})
	if err != nil {
		panic(err) // maps of strings always encode
	}
	return raw
}

// LoadDatabase restores the dump into the scratch database.
func (k Kubectl) LoadDatabase(ctx context.Context, dump []byte) error {
	_, err := k.raw(ctx, dump, "-n", scratchNamespace, "exec", "-i", scratchPod, "-c", "postgres", "--",
		"pg_restore", "-h", "127.0.0.1", "-U", "postgres", "-d", "gitea", "--no-owner", "--no-acl", "--exit-on-error")
	return err
}

// CheckObjects prints one line per repository: ok, or what git fsck said.
func (k Kubectl) CheckObjects(ctx context.Context) (int, []string, error) {
	out, err := k.kubectl(ctx, nil, "-n", scratchNamespace, "exec", scratchPod, "-c", "gitea", "--", "sh", "-c",
		`cd `+repositoriesRoot+` && for r in */*.git; do
  [ -d "$r" ] || continue
  if said=$(git -c safe.directory='*' -C "$r" fsck --full --no-dangling --no-progress 2>&1); then echo "ok $r"; else echo "bad $r: $(echo "$said" | head -3 | tr '\n' ' ')"; fi
done`)
	if err != nil {
		return 0, nil, err
	}
	checked := 0
	var damaged []string
	for line := range strings.Lines(out) {
		checked++
		if bad, found := strings.CutPrefix(strings.TrimSpace(line), "bad "); found {
			damaged = append(damaged, bad)
		}
	}
	return checked, damaged, nil
}

// ReadMarker reads the marker file from the restored repository.
func (k Kubectl) ReadMarker(ctx context.Context, repo string) (string, error) {
	return k.kubectl(ctx, nil, "-n", scratchNamespace, "exec", scratchPod, "-c", "gitea", "--",
		"git", "-c", "safe.directory=*", "-C", repositoriesRoot+"/"+strings.ToLower(repo)+".git", "show", "main:marker")
}

// Cleanup removes everything the drill makes besides the marker repository. A
// VolumeSnapshotContent of the restore points at the backup's snapshot and keeps it, so it
// goes first; Velero then deletes the snapshot with the backup.
func (k Kubectl) Cleanup(ctx context.Context, backup string) error {
	steps := [][]string{
		{"-n", k.Namespace, "delete", "pod", dumpPod, "--ignore-not-found", "--grace-period=1"},
		{"delete", "namespace", scratchNamespace, "--ignore-not-found", "--wait=true", "--timeout=4m"},
		{"delete", "volumesnapshotcontents.snapshot.storage.k8s.io", "-l", "velero.io/restore-name=" + backup, "--ignore-not-found", "--timeout=1m"},
		{"-n", k.VeleroNamespace, "delete", "restores.velero.io", backup, "--ignore-not-found", "--timeout=1m"},
	}
	for _, step := range steps {
		if _, err := k.raw(ctx, nil, step...); err != nil {
			return err
		}
	}
	exists := func() (bool, error) {
		out, err := k.kubectl(ctx, nil, "-n", k.VeleroNamespace, "get", "backups.velero.io", backup, "--ignore-not-found", "-o", "name")
		return out != "", err
	}
	if there, err := exists(); err != nil || !there {
		return err
	}
	request, err := json.Marshal(map[string]any{
		"apiVersion": "velero.io/v1", "kind": "DeleteBackupRequest",
		"metadata": map[string]any{"generateName": backup + "-", "namespace": k.VeleroNamespace},
		"spec":     map[string]string{"backupName": backup},
	})
	if err != nil {
		return err
	}
	if _, err := k.raw(ctx, request, "create", "-f", "-"); err != nil {
		return err
	}
	if err := poll(ctx, 2*time.Minute, func() (bool, error) { there, err := exists(); return !there, err }); err != nil {
		return fmt.Errorf("velero did not delete the backup %s: %w", backup, err)
	}
	return nil
}

func poll(ctx context.Context, timeout time.Duration, done func() (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		ok, err := done()
		if err != nil || ok {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
