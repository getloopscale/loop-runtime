// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package workflowrun is the cell side of single executions of workflow stages (phase 6.1 of
// #1062; formal/runs/WorkflowRun.tla): the renderer of a run's Job from its executable
// snapshot, and the controller that owns the Job of each WorkflowRun.
package workflowrun

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
)

// SnapshotVersion is the version of the executable snapshot this renderer knows. A snapshot
// of another version is refused: what it adds could change what the Job may do.
const SnapshotVersion = 1

// The paths and names inside a run's pod. The program reads its input and writes its output
// at the paths its environment names; the start gate's wrapper runs it as a child.
const (
	ContainerName  = "run"
	EntryContainer = "run-entry"
	EntryDir       = "/loopscale/bin"
	EntryPath      = EntryDir + "/run-entry"
	OutputDir      = "/loopscale/output"
	OutputPath     = OutputDir + "/output"
	InputDir       = "/loopscale/input"
	InputPath      = InputDir + "/input"
	GateTokenDir   = "/var/run/secrets/loopscale"
	GateTokenPath  = GateTokenDir + "/token"
	GateCADir      = "/loopscale/gate"
	GateCAPath     = GateCADir + "/ca.crt"
	// GateAudience is the audience of the token the run gate authenticates a pod by.
	GateAudience = "loopscale-run-gate"
	// GateTokenSeconds is the lifetime of the pod's token; the kubelet renews it.
	GateTokenSeconds = 600
)

// ErrSnapshotRefused is a snapshot the cell does not run: another version, an image by tag,
// a deadline that differs from the API's command, a name the platform reserves. The agent
// leaves such a run unacknowledged and raises it: the API generates snapshots by
// construction, so one refused here is a bug, not a request to retry.
var ErrSnapshotRefused = errors.New("the cell refuses the run's snapshot")

// Snapshot is the executable snapshot of a stage, as the API's StartRun writes it
// (scratchpad contract v1.1 of slice 6.1).
type Snapshot struct {
	Version               int               `json:"version"`
	Component             string            `json:"component"`
	Image                 string            `json:"image"`
	Command               []string          `json:"command"`
	ActiveDeadlineSeconds int64             `json:"activeDeadlineSeconds"`
	Resources             SnapshotResources `json:"resources"`
	PriorityClassName     string            `json:"priorityClassName"`
	Env                   map[string]string `json:"env"`
	Secrets               []SnapshotSecret  `json:"secrets"`
}

// SnapshotResources is what the run's container asks for and is limited to.
type SnapshotResources struct {
	CPUMillis             int64 `json:"cpuMillis"`
	MemoryBytes           int64 `json:"memoryBytes"`
	EphemeralStorageBytes int64 `json:"ephemeralStorageBytes"`
}

// SnapshotSecret is one secret of the run: the environment variable Name, read from key Name
// of the Secret the platform holds for the pinned version.
type SnapshotSecret struct {
	Name    string `json:"name"`
	Secret  string `json:"secret"`
	Version string `json:"version"`
}

var (
	imageByDigest = regexp.MustCompile(`^[^\s@]+@sha256:[0-9a-f]{64}$`)
	envName       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	secretName    = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	dnsSubdomain  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)
)

// reservedEnvPrefix is the prefix of the variables the platform sets in the run's container.
const reservedEnvPrefix = "LOOPSCALE_"

func refused(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrSnapshotRefused}, args...)...)
}

// ParseSnapshot reads the snapshot of a WorkflowRun and checks it against the run: its
// digest, its version, its component, its deadline, an image by digest and no name the
// platform reserves. Unknown fields are refused: a field this renderer does not know could
// change what the Job may do.
func ParseSnapshot(wr *loopruntimev1.WorkflowRun) (Snapshot, error) {
	sum := sha256.Sum256(wr.Spec.Snapshot)
	if hex.EncodeToString(sum[:]) != wr.Spec.SnapshotDigest {
		return Snapshot{}, refused("the snapshot does not match its digest %s", wr.Spec.SnapshotDigest)
	}
	var s Snapshot
	dec := json.NewDecoder(bytes.NewReader(wr.Spec.Snapshot))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return Snapshot{}, refused("the snapshot is not a snapshot of version %d: %v", SnapshotVersion, err)
	}
	if dec.More() {
		return Snapshot{}, refused("the snapshot holds more than one value")
	}
	switch {
	case s.Version != SnapshotVersion:
		return Snapshot{}, refused("the snapshot is of version %d; this cell knows version %d", s.Version, SnapshotVersion)
	case s.Component != wr.Spec.Component:
		return Snapshot{}, refused("the snapshot is of component %q, the run of %q", s.Component, wr.Spec.Component)
	case !imageByDigest.MatchString(s.Image):
		return Snapshot{}, refused("the image %q is not named by digest", s.Image)
	case len(s.Command) == 0:
		return Snapshot{}, refused("the snapshot has no command")
	case s.ActiveDeadlineSeconds != wr.Spec.ActiveDeadlineSeconds:
		return Snapshot{}, refused("the snapshot's deadline is %ds, the API's command says %ds", s.ActiveDeadlineSeconds, wr.Spec.ActiveDeadlineSeconds)
	case s.Resources.CPUMillis < 1 || s.Resources.MemoryBytes < 1 || s.Resources.EphemeralStorageBytes < 1:
		return Snapshot{}, refused("the resources %+v are not all positive", s.Resources)
	case !dnsSubdomain.MatchString(s.PriorityClassName):
		return Snapshot{}, refused("the priority class %q is not a name", s.PriorityClassName)
	}
	for name := range s.Env {
		if !envName.MatchString(name) || strings.HasPrefix(name, reservedEnvPrefix) {
			return Snapshot{}, refused("the variable %q is not a name, or one the platform reserves", name)
		}
	}
	for i, sec := range s.Secrets {
		switch {
		case !secretName.MatchString(sec.Name) || strings.HasPrefix(sec.Name, reservedEnvPrefix):
			return Snapshot{}, refused("the secret %q is not a secret name, or one the platform reserves", sec.Name)
		case !dnsSubdomain.MatchString(sec.Secret) || sec.Version == "":
			return Snapshot{}, refused("the secret %s names Secret %q at version %q", sec.Name, sec.Secret, sec.Version)
		case slices.ContainsFunc(s.Secrets[:i], func(o SnapshotSecret) bool { return o.Name == sec.Name }):
			return Snapshot{}, refused("the secret %s appears twice", sec.Name)
		}
		if _, ok := s.Env[sec.Name]; ok {
			return Snapshot{}, refused("%s is both a variable and a secret", sec.Name)
		}
	}
	return s, nil
}

// RenderConfig is what the cell adds to every run's Job.
type RenderConfig struct {
	// EntryImage is the image, by digest, that holds the start gate's wrapper.
	EntryImage string
	// GateService is the run gate's Service. The pod reaches it by its cluster DNS name
	// through a host alias to its ClusterIP: the Run namespace's network policies let no DNS
	// query out.
	GateService types.NamespacedName
	// GatePort is the run gate's https port.
	GatePort int32
	// GateCAConfigMap is the ConfigMap of the Run namespace that holds the run gate's CA
	// bundle under ca.crt.
	GateCAConfigMap string
}

// Validate checks the configuration.
func (c RenderConfig) Validate() error {
	switch {
	case !imageByDigest.MatchString(c.EntryImage):
		return fmt.Errorf("workflow runs: the entry image %q is not named by digest", c.EntryImage)
	case c.GateService.Name == "" || c.GateService.Namespace == "" || c.GatePort < 1:
		return fmt.Errorf("workflow runs: the run gate %v:%d is not a Service and port", c.GateService, c.GatePort)
	case c.GateCAConfigMap == "":
		return errors.New("workflow runs: no run gate CA ConfigMap")
	}
	return nil
}

// GateHost is the run gate's cluster DNS name, the name its certificate holds.
func (c RenderConfig) GateHost() string {
	return c.GateService.Name + "." + c.GateService.Namespace + ".svc"
}

// Labels are the labels of a run's Job and pods: the run's ID, and the environment's
// identity the cell's admission policy reads.
func Labels(wr *loopruntimev1.WorkflowRun) map[string]string {
	return map[string]string{
		loopruntimev1.LabelRunID:         wr.Spec.RunID,
		celldelivery.TenantIDLabel:       wr.Spec.Identity.TenantID,
		celldelivery.ProjectIDLabel:      wr.Spec.Identity.ProjectID,
		celldelivery.EnvironmentUIDLabel: wr.Spec.Identity.EnvironmentUID,
	}
}

// ErrNotARunNamespace is a WorkflowRun in a namespace whose parameter does not authorize the
// run's environment for its executions.
var ErrNotARunNamespace = errors.New("the namespace is not the Run namespace of the run's environment")

// ProfileOf is the execution profile a run's pod runs under: the one the namespace's
// parameter authorizes, when the namespace is the Run namespace of the run's environment
// and the snapshot asks for the profile's PriorityClass. The ServiceAccount is never the
// snapshot's: it is the Run namespace's own, which holds no permission.
func ProfileOf(wr *loopruntimev1.WorkflowRun, s Snapshot, param *loopruntimev1.CellEnvironment) (loopruntimev1.ExecutionProfile, error) {
	switch {
	case param.Spec.Role != loopruntimev1.NamespaceRoleRun:
		return loopruntimev1.ExecutionProfile{}, fmt.Errorf("%w: the namespace has role %q", ErrNotARunNamespace, param.Spec.Role)
	case param.Spec.Identity != wr.Spec.Identity:
		return loopruntimev1.ExecutionProfile{}, fmt.Errorf("%w: the namespace is authorized for %+v, the run is of %+v", ErrNotARunNamespace, param.Spec.Identity, wr.Spec.Identity)
	case s.PriorityClassName != param.Spec.ExecutionProfile.PriorityClassName:
		return loopruntimev1.ExecutionProfile{}, refused("the snapshot asks for priority class %q, the environment runs at %q", s.PriorityClassName, param.Spec.ExecutionProfile.PriorityClassName)
	}
	return param.Spec.ExecutionProfile, nil
}

// RenderJob is the run's Job: suspended, under the run's name, owned by the WorkflowRun as
// its controller, held by the condition finalizer, and run once (parallelism and completions
// of one, no retry, a pod never restarted). Its pods carry the outcome finalizer from the
// template, so a pod the Job controller creates late carries it too.
// gateIP is the ClusterIP of the run gate's Service, which the pod's host alias names.
func RenderJob(wr *loopruntimev1.WorkflowRun, s Snapshot, profile loopruntimev1.ExecutionProfile, cfg RenderConfig, gateIP string) *batchv1.Job {
	labels := Labels(wr)
	quantity := func(n int64, f resource.Format) resource.Quantity { return *resource.NewQuantity(n, f) }
	limits := corev1.ResourceList{
		corev1.ResourceCPU:              *resource.NewMilliQuantity(s.Resources.CPUMillis, resource.DecimalSI),
		corev1.ResourceMemory:           quantity(s.Resources.MemoryBytes, resource.BinarySI),
		corev1.ResourceEphemeralStorage: quantity(s.Resources.EphemeralStorageBytes, resource.BinarySI),
	}
	volumes := []corev1.Volume{
		{Name: "run-entry", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "output", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "gate-token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
				Audience: GateAudience, ExpirationSeconds: ptr.To[int64](GateTokenSeconds), Path: "token",
			}}},
		}}},
		{Name: "gate-ca", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: cfg.GateCAConfigMap},
			Items:                []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
		}}},
	}
	mounts := []corev1.VolumeMount{
		{Name: "run-entry", MountPath: EntryDir, ReadOnly: true},
		{Name: "output", MountPath: OutputDir},
		{Name: "gate-token", MountPath: GateTokenDir, ReadOnly: true},
		{Name: "gate-ca", MountPath: GateCADir, ReadOnly: true},
	}
	env := []corev1.EnvVar{
		{Name: "LOOPSCALE_RUN_ID", Value: wr.Spec.RunID},
		{Name: "LOOPSCALE_WORKFLOW_ID", Value: wr.Spec.WorkflowID},
		{Name: "LOOPSCALE_STAGE", Value: strconv.Itoa(int(wr.Spec.Stage))},
		{Name: "LOOPSCALE_ATTEMPT", Value: strconv.Itoa(int(wr.Spec.Attempt))},
		{Name: "LOOPSCALE_OUTPUT_PATH", Value: OutputPath},
		{Name: "LOOPSCALE_RUN_GATE_URL", Value: fmt.Sprintf("https://%s:%d", cfg.GateHost(), cfg.GatePort)},
		{Name: "LOOPSCALE_RUN_GATE_TOKEN", Value: GateTokenPath},
		{Name: "LOOPSCALE_RUN_GATE_CA", Value: GateCAPath},
	}
	if in := wr.Spec.Input; in != nil {
		volumes = append(volumes, corev1.Volume{Name: "input", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
		mounts = append(mounts, corev1.VolumeMount{Name: "input", MountPath: InputDir})
		env = append(env,
			corev1.EnvVar{Name: "LOOPSCALE_INPUT_PATH", Value: InputPath},
			corev1.EnvVar{Name: "LOOPSCALE_INPUT_DIGEST", Value: "sha256:" + in.Digest})
	}
	for _, name := range slices.Sorted(maps.Keys(s.Env)) {
		env = append(env, corev1.EnvVar{Name: name, Value: s.Env[name]})
	}
	for _, sec := range s.Secrets {
		env = append(env, corev1.EnvVar{Name: sec.Name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: sec.Secret}, Key: sec.Name,
		}}})
	}
	restricted := &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		RunAsNonRoot:             ptr.To(true),
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	entryLimits := corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("32Mi"),
		corev1.ResourceEphemeralStorage: resource.MustParse("64Mi"),
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: loopruntimev1.RunObjectName(wr.Spec.RunID), Namespace: wr.Namespace, Labels: labels,
			Annotations: map[string]string{loopruntimev1.AnnotationRunSnapshotDigest: wr.Spec.SnapshotDigest},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: loopruntimev1.GroupVersion.String(), Kind: "WorkflowRun", Name: wr.Name, UID: wr.UID,
				Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(true),
			}},
			Finalizers: []string{loopruntimev1.RunJobFinalizer},
		},
		Spec: batchv1.JobSpec{
			Suspend:               ptr.To(true),
			Parallelism:           ptr.To[int32](1),
			Completions:           ptr.To[int32](1),
			BackoffLimit:          ptr.To[int32](0),
			ActiveDeadlineSeconds: ptr.To(s.ActiveDeadlineSeconds),
			// A pod is replaced only once it failed for good, never while one still
			// terminates; with no retry, a failed pod fails the Job.
			PodReplacementPolicy: ptr.To(batchv1.Failed),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Finalizers: []string{loopruntimev1.RunPodFinalizer}},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					ServiceAccountName:           profile.ServiceAccountName,
					AutomountServiceAccountToken: ptr.To(false),
					EnableServiceLinks:           ptr.To(false),
					HostAliases:                  []corev1.HostAlias{{IP: gateIP, Hostnames: []string{cfg.GateHost()}}},
					PriorityClassName:            profile.PriorityClassName,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: ptr.To(true), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Volumes: volumes,
					InitContainers: []corev1.Container{{
						Name: EntryContainer, Image: cfg.EntryImage, Command: []string{"/run-entry", "install", EntryPath},
						VolumeMounts:    []corev1.VolumeMount{{Name: "run-entry", MountPath: EntryDir}},
						Resources:       corev1.ResourceRequirements{Requests: entryLimits, Limits: entryLimits},
						SecurityContext: restricted,
					}},
					Containers: []corev1.Container{{
						Name: ContainerName, Image: s.Image,
						Command:         append([]string{EntryPath, "exec", "--"}, s.Command...),
						Env:             env,
						VolumeMounts:    mounts,
						Resources:       corev1.ResourceRequirements{Requests: limits, Limits: limits},
						SecurityContext: restricted,
					}},
				},
			},
		},
	}
}
